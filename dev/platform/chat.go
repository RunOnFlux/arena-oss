package platform

import (
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Chat outside a match, as the platform's chat module keeps it (docs/web-sdk.md, Chat), at the values a game starts with:
// parties and direct channels. Guild and world channels are made with a server key, which arena dev has none of, and there is
// no word filter.

const (
	kindParty  = "CHANNEL_KIND_PARTY"
	kindDirect = "CHANNEL_KIND_DIRECT"

	channelMembers    = 100
	channelsPerPlayer = 50
	messageBytes      = 500
	messagePage       = 50
	messagesKept      = 2000 // of a channel
	reasonBytes       = 500
	clientIDLength    = 64
	playerIDLength    = 128
	messageAgain      = time.Minute // a clientMessageId sent again is the same message
	chatRate          = 5
	chatWindow        = 10 * time.Second
)

type channelMember struct {
	PlayerID string    `json:"playerId"`
	JoinedAt time.Time `json:"joinedAt"`
}

type message struct {
	ChannelID string    `json:"channelId"`
	Seq       uint32    `json:"seq"`
	MessageID string    `json:"messageId"`
	SenderID  string    `json:"senderId"`
	Text      string    `json:"text"`
	SentAt    time.Time `json:"sentAt"`
	client    string
}

type channel struct {
	ChannelID     string    `json:"channelId"`
	Kind          string    `json:"kind"`
	Owner         string    `json:"ownerId,omitzero"`
	MemberCount   int       `json:"memberCount"`
	LastSeq       uint32    `json:"lastSeq,omitzero"`
	LastMessageAt time.Time `json:"lastMessageAt,omitzero"`
	CreatedAt     time.Time `json:"createdAt"`

	pair     string // a direct channel's two players
	members  []channelMember
	messages []message
}

type chat struct {
	channels []*channel // oldest first
	sent     map[string]window
	sockets  map[string][]*socket // by player, oldest first
}

// window counts a player's messages from since on.
type window struct {
	since time.Time
	n     int
}

func newChat() chat { return chat{sent: map[string]window{}, sockets: map[string][]*socket{}} }

func (c *channel) has(player string) bool {
	return slices.ContainsFunc(c.members, func(m channelMember) bool { return m.PlayerID == player })
}

func (c *channel) view() map[string]channel {
	c.MemberCount = len(c.members)
	return map[string]channel{"channel": *c}
}

// channelOf reads a channel the player is in. With p.mu held.
func (p *Platform) channelOf(c caller, id string) (*channel, *refusal) {
	for _, ch := range p.chat.channels {
		if ch.ChannelID == id && ch.has(c.player) {
			return ch, nil
		}
	}
	return nil, refuse(http.StatusNotFound, "not_found", "no such channel")
}

func playerIDs(players []string) *refusal {
	if slices.ContainsFunc(players, func(id string) bool { return id == "" || len(id) > playerIDLength }) || len(players) > channelMembers {
		return invalid("playerIds are at most %d players' IDs, each of at most %d characters", channelMembers, playerIDLength)
	}
	return nil
}

// add puts players into a channel, all or none, and tells them.
func (p *Platform) add(ch *channel, players []string) *refusal {
	players = slices.DeleteFunc(slices.Compact(slices.Sorted(slices.Values(players))), ch.has)
	if len(ch.members)+len(players) > channelMembers {
		return full("chat_channel_max_members", "this channel has at most %d players", channelMembers)
	}
	for _, id := range players {
		n := 0
		for _, other := range p.chat.channels {
			if other.has(id) {
				n++
			}
		}
		if n >= channelsPerPlayer {
			return full("chat_player_max_channels", "a player is in at most %d channels", channelsPerPlayer)
		}
	}
	for _, id := range players {
		ch.members = append(ch.members, channelMember{id, time.Now().UTC()})
		p.tell(id, "chat.channel.joined", map[string]string{"channelId": ch.ChannelID})
	}
	return nil
}

func (p *Platform) listChannels(c caller, _ *http.Request, _ []byte) (any, *refusal) {
	var out struct {
		Channels []channel `json:"channels,omitempty"`
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, ch := range slices.Backward(p.chat.channels) {
		if ch.has(c.player) {
			out.Channels = append(out.Channels, ch.view()["channel"])
		}
	}
	return out, nil
}

func (p *Platform) createChannel(c caller, _ *http.Request, body []byte) (any, *refusal) {
	var in struct {
		Kind      string   `json:"kind"`
		PlayerIDs []string `json:"playerIds"`
		Name      string   `json:"name"`
		Key       string   `json:"key"`
	}
	if no := decode(body, &in); no != nil {
		return nil, no
	}
	if no := playerIDs(in.PlayerIDs); no != nil {
		return nil, no
	}
	ch := &channel{ChannelID: newID("ch"), Kind: in.Kind, CreatedAt: time.Now().UTC()}
	players := append(slices.Clone(in.PlayerIDs), c.player)
	switch in.Kind {
	case kindParty:
		ch.Owner = c.player
	case kindDirect:
		players = slices.Compact(slices.Sorted(slices.Values(players)))
		if len(players) != 2 { //nolint:mnd // a direct channel is of two
			return nil, invalid("a direct channel is of two players: name the other one")
		}
		ch.pair = strings.Join(players, "/")
	case "CHANNEL_KIND_GUILD", "CHANNEL_KIND_WORLD":
		return nil, refuse(http.StatusForbidden, "permission_denied", "a player makes a party or a direct channel: guild and world channels are made with a server key")
	default:
		return nil, invalid("kind is CHANNEL_KIND_PARTY, _DIRECT, _GUILD or _WORLD")
	}
	if in.Name != "" || in.Key != "" {
		return nil, invalid("only a server key gives a channel a name or a key")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if ch.pair != "" {
		if i := slices.IndexFunc(p.chat.channels, func(had *channel) bool { return had.pair == ch.pair }); i >= 0 {
			// Made again, it brings back who asks, never the other one.
			ch, players = p.chat.channels[i], []string{c.player}
		}
	}
	if no := p.add(ch, players); no != nil {
		return nil, no
	}
	if !slices.Contains(p.chat.channels, ch) {
		p.chat.channels = append(p.chat.channels, ch)
	}
	return ch.view(), nil
}

func (p *Platform) getChannel(c caller, r *http.Request, _ []byte) (any, *refusal) {
	p.mu.Lock()
	defer p.mu.Unlock()
	ch, no := p.channelOf(c, r.PathValue("channelId"))
	if no != nil {
		return nil, no
	}
	return ch.view(), nil
}

func (p *Platform) listMembers(c caller, r *http.Request, _ []byte) (any, *refusal) {
	p.mu.Lock()
	defer p.mu.Unlock()
	ch, no := p.channelOf(c, r.PathValue("channelId"))
	if no != nil {
		return nil, no
	}
	return map[string][]channelMember{"members": slices.Clone(ch.members)}, nil
}

func ownsParty(ch *channel, player string) *refusal {
	if ch.Kind != kindParty || ch.Owner != player {
		return refuse(http.StatusForbidden, "permission_denied", "only a party's owner, or the studio's server, adds and removes others")
	}
	return nil
}

func (p *Platform) addMembers(c caller, r *http.Request, body []byte) (any, *refusal) {
	var in struct {
		PlayerIDs []string `json:"playerIds"`
	}
	if no := decode(body, &in); no != nil {
		return nil, no
	}
	if no := playerIDs(in.PlayerIDs); no != nil {
		return nil, no
	}
	if len(in.PlayerIDs) == 0 {
		return nil, invalid("playerIds names at least one player")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	ch, no := p.channelOf(c, r.PathValue("channelId"))
	switch {
	case no != nil:
	case ch.Kind == kindDirect:
		no = precondition("failed_precondition", "a direct channel is of its two players: make a party")
	default:
		no = ownsParty(ch, c.player)
	}
	if no == nil {
		no = p.add(ch, in.PlayerIDs)
	}
	if no != nil {
		return nil, no
	}
	return ch.view(), nil
}

func (p *Platform) removeMember(c caller, r *http.Request, _ []byte) (any, *refusal) {
	who := r.PathValue("playerId")
	p.mu.Lock()
	defer p.mu.Unlock()
	ch, no := p.channelOf(c, r.PathValue("channelId"))
	if no != nil {
		if who == c.player { // who leaves twice has left
			return nil, nil
		}
		return nil, no
	}
	if who != c.player {
		if no := ownsParty(ch, c.player); no != nil {
			return nil, no
		}
	}
	if !ch.has(who) {
		return nil, nil
	}
	ch.members = slices.DeleteFunc(ch.members, func(m channelMember) bool { return m.PlayerID == who })
	switch {
	case len(ch.members) == 0:
		p.chat.channels = slices.DeleteFunc(p.chat.channels, func(x *channel) bool { return x == ch })
	case ch.Owner == who:
		ch.Owner = ch.members[0].PlayerID
	}
	p.tell(who, "chat.channel.left", map[string]string{"channelId": ch.ChannelID})
	return nil, nil
}

// written is whether there is something to read in a text, without control characters.
func written(text string) bool {
	return utf8.ValidString(text) && strings.TrimSpace(text) != "" &&
		!strings.ContainsFunc(text, func(r rune) bool { return unicode.IsControl(r) && r != '\n' && r != '\t' })
}

func (p *Platform) sendMessage(c caller, r *http.Request, body []byte) (any, *refusal) {
	var in struct {
		Text            string `json:"text"`
		ClientMessageID string `json:"clientMessageId"`
	}
	if no := decode(body, &in); no != nil {
		return nil, no
	}
	switch {
	case len(in.Text) > messageBytes:
		return nil, full("chat_message_max_bytes", "a message has at most %d bytes in this game", messageBytes)
	case !written(in.Text):
		return nil, invalid("text is required: a message to read, without control characters")
	case len(in.ClientMessageID) > clientIDLength || strings.ContainsFunc(in.ClientMessageID, notIDRune):
		return nil, invalid("clientMessageId has at most %d characters of A-Z a-z 0-9 _ -", clientIDLength)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	w := p.chat.sent[c.player]
	if now.Sub(w.since) >= chatWindow {
		w = window{since: now}
	}
	if w.n++; w.n > chatRate {
		return nil, full("rate_limited", "at most %d messages in %s", chatRate, chatWindow)
	}
	p.chat.sent[c.player] = w
	ch, no := p.channelOf(c, r.PathValue("channelId"))
	if no != nil {
		return nil, no
	}
	if in.ClientMessageID != "" {
		for _, m := range slices.Backward(ch.messages) {
			if m.client == in.ClientMessageID && m.SenderID == c.player && now.Sub(m.SentAt) < messageAgain {
				return map[string]message{"message": m}, nil
			}
		}
	}
	ch.LastSeq++
	ch.LastMessageAt = now.UTC()
	m := message{ChannelID: ch.ChannelID, Seq: ch.LastSeq, MessageID: newID("msg"), SenderID: c.player, Text: in.Text, SentAt: now.UTC(), client: in.ClientMessageID}
	ch.messages = append(ch.messages, m)
	ch.messages = ch.messages[max(0, len(ch.messages)-messagesKept):]
	for _, x := range ch.members {
		p.tell(x.PlayerID, "chat.message", m)
	}
	return map[string]message{"message": m}, nil
}

func notIDRune(r rune) bool {
	return (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') && r != '-' && r != '_'
}

func (p *Platform) listMessages(c caller, r *http.Request, _ []byte) (any, *refusal) {
	q := r.URL.Query()
	if q.Has("afterSeq") && q.Has("beforeSeq") {
		return nil, invalid("afterSeq or beforeSeq, not both")
	}
	number := func(name string, otherwise uint64) (uint32, *refusal) {
		if !q.Has(name) {
			return uint32(otherwise), nil
		}
		n, err := strconv.ParseUint(q.Get(name), 10, 32)
		if err != nil {
			return 0, invalid("%s is a number", name)
		}
		return uint32(n), nil
	}
	after, no := number("afterSeq", 0)
	if no != nil {
		return nil, no
	}
	before, no := number("beforeSeq", math.MaxUint32)
	if no != nil {
		return nil, no
	}
	size, no := number("limit", messagePage)
	if no != nil {
		return nil, no
	}
	if size == 0 || size > messagePage {
		size = messagePage
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	ch, no := p.channelOf(c, r.PathValue("channelId"))
	if no != nil {
		return nil, no
	}
	var out struct {
		Messages []message `json:"messages,omitempty"`
		More     bool      `json:"more,omitzero"`
	}
	for _, m := range ch.messages {
		if m.Seq > after && m.Seq < before {
			out.Messages = append(out.Messages, m)
		}
	}
	if n := len(out.Messages) - int(size); n > 0 {
		out.More = true
		if q.Has("afterSeq") {
			out.Messages = out.Messages[:size]
		} else {
			out.Messages = out.Messages[n:]
		}
	}
	return out, nil
}

// reportMessage checks a report and keeps nothing: nobody reads reports here.
func (p *Platform) reportMessage(c caller, _ *http.Request, body []byte) (any, *refusal) {
	var in struct {
		PlayerID  string `json:"playerId"`
		ChannelID string `json:"channelId"`
		Seq       uint32 `json:"seq"`
		Reason    string `json:"reason"`
	}
	if no := decode(body, &in); no != nil {
		return nil, no
	}
	switch {
	case in.PlayerID != "" && in.PlayerID != c.player:
		return nil, refuse(http.StatusForbidden, "permission_denied", "a player reports a message with their own token")
	case !written(in.Reason) || len(in.Reason) > reasonBytes:
		return nil, invalid("a reason is required, of at most %d bytes", reasonBytes)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	ch, no := p.channelOf(c, in.ChannelID)
	if no != nil {
		return nil, no
	}
	if !slices.ContainsFunc(ch.messages, func(m message) bool { return m.Seq == in.Seq }) {
		return nil, refuse(http.StatusNotFound, "not_found", "no such message")
	}
	return map[string]string{"reportId": newID("rpt")}, nil
}
