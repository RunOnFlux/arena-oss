package launcherapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Hold is the longest the agent holds GET /desired before it answers 204 (launcher.yaml). A format of the wire,
// not a tunable: the client waits a little longer before it gives up on a call.
const Hold = 25 * time.Second

// callSlack is how much longer than Hold the client waits for an answer.
const callSlack = 10 * time.Second

// ErrUnauthorized is the agent's 401: no key, the wrong key, or an agent that has none.
var ErrUnauthorized = errors.New("launcherapi: the agent refused the key")

// Client is the launcher's side of the wire.
type Client struct {
	// URL is AGENT_URL; Key is LAUNCHER_KEY as given (64 hex characters).
	URL string
	Key string
	// AppName is the launcher's FLUX_APP_NAME, which a desired state that names none gives the game.
	AppName string
	// HTTP is the client to call with; nil is a client of its own.
	HTTP *http.Client
}

func (c *Client) http() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return http.DefaultClient
}

func (c *Client) do(ctx context.Context, method, path string, body any, out any) (int, error) {
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return 0, err
		}
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(c.URL, "/")+Prefix+path, r)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer "+c.Key)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http().Do(req)
	if err != nil {
		return 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	switch {
	case resp.StatusCode == http.StatusUnauthorized:
		return resp.StatusCode, ErrUnauthorized
	case resp.StatusCode == http.StatusOK && out != nil:
		return resp.StatusCode, json.NewDecoder(io.LimitReader(resp.Body, MaxBatchBytes)).Decode(out)
	case resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusNoContent:
		return resp.StatusCode, nil
	}
	var e Error
	_ = json.NewDecoder(io.LimitReader(resp.Body, 4<<10)).Decode(&e)
	return resp.StatusCode, fmt.Errorf("launcherapi: %s %s: %d %s %s", method, path, resp.StatusCode, e.Code, e.Message)
}

// Desired waits for a desired state of a generation other than after, asking again after each 204, until ctx ends
// or a call fails. A state naming no agent URL or app name gets the client's.
func (c *Client) Desired(ctx context.Context, after uint64) (Desired, error) {
	for {
		cctx, cancel := context.WithTimeout(ctx, Hold+callSlack)
		var d Desired
		code, err := c.do(cctx, http.MethodGet, "/desired?after="+strconv.FormatUint(after, 10), nil, &d)
		cancel()
		if err != nil {
			return Desired{}, err
		}
		if code == http.StatusNoContent {
			if ctx.Err() != nil {
				return Desired{}, ctx.Err()
			}
			continue
		}
		if d.AgentURL == "" {
			d.AgentURL = c.URL
		}
		if d.AppName == "" {
			d.AppName = c.AppName
		}
		return d, nil
	}
}

// Report puts the actual state.
func (c *Client) Report(ctx context.Context, a Actual) error {
	_, err := c.do(ctx, http.MethodPut, "/actual", a, nil)
	return err
}

// Logs hands over lines, in batches within MaxBatchLines and MaxBatchBytes.
func (c *Client) Logs(ctx context.Context, lines []LogLine) error {
	for len(lines) > 0 {
		n, size := 0, 0
		for n < len(lines) && n < MaxBatchLines {
			size += len(lines[n].Text) + 64 //nolint:mnd // the JSON around a line
			if size > MaxBatchBytes && n > 0 {
				break
			}
			n++
		}
		if _, err := c.do(ctx, http.MethodPost, "/logs", LogBatch{Lines: lines[:n]}, nil); err != nil {
			return err
		}
		lines = lines[n:]
	}
	return nil
}
