package game

import (
	"net/http"
	"strings"
	"time"
)

// retrying sends the game's calls to the agent and retries one that did not reach it (refused, reset, or cut off
// before its answer) every `every` until it is answered or its context ends: the agent's container may restart while
// the game plays, and the game keeps its match through it (contract 1.1, Agent restarts). Heartbeats are not retried:
// the next one goes out on time.
type retrying struct {
	next  http.RoundTripper
	every time.Duration
}

func (t retrying) RoundTrip(r *http.Request) (*http.Response, error) {
	for {
		resp, err := t.next.RoundTrip(r)
		if err == nil || r.Context().Err() != nil || strings.HasSuffix(r.URL.Path, "/heartbeat") {
			return resp, err
		}
		if r.Body != nil && r.Body != http.NoBody { // send the body again
			if r.GetBody == nil {
				return resp, err
			}
			body, berr := r.GetBody()
			if berr != nil {
				return resp, err
			}
			r = r.Clone(r.Context())
			r.Body = body
		}
		select {
		case <-r.Context().Done():
			return nil, r.Context().Err()
		case <-time.After(t.every):
		}
	}
}
