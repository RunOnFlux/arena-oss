package launcherapi

import (
	"context"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Backend is the agent's side of the wire.
type Backend interface {
	// Desired returns the desired state when its generation is not after, waiting for one until ctx ends; false
	// when there is none.
	Desired(ctx context.Context, after uint64) (Desired, bool)
	// Actual takes the launcher's report.
	Actual(a Actual)
	// Logs takes log lines.
	Logs(lines []LogLine)
}

// maxActualBytes bounds PUT /actual's body: a report is a few hundred bytes.
const maxActualBytes = 64 << 10

// Handler serves the wire under Prefix (mount it at Prefix+"/"). key gives the deployment's key, nil when the slot
// has none: every call is then refused (N11). hold is how long GET /desired waits, at most Hold.
func Handler(key func() []byte, b Backend, hold time.Duration) http.Handler {
	hold = min(hold, Hold)
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+Prefix+"/desired", func(w http.ResponseWriter, r *http.Request) {
		after, err := strconv.ParseUint(r.URL.Query().Get("after"), 10, 64)
		if err != nil && r.URL.Query().Get("after") != "" {
			refuse(w, http.StatusBadRequest, "bad_request", "after is not a generation")
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), hold)
		defer cancel()
		d, ok := b.Desired(ctx, after)
		if !ok {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(d)
	})
	mux.HandleFunc("PUT "+Prefix+"/actual", func(w http.ResponseWriter, r *http.Request) {
		var a Actual
		if err := decode(r, maxActualBytes, &a); err != nil {
			refuse(w, http.StatusBadRequest, "bad_request", err.Error())
			return
		}
		b.Actual(a)
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("POST "+Prefix+"/logs", func(w http.ResponseWriter, r *http.Request) {
		var lb LogBatch
		if err := decode(r, MaxBatchBytes+MaxBatchLines*128, &lb); err != nil { //nolint:mnd // the JSON around each line
			code, status := "bad_request", http.StatusBadRequest
			if errors.Is(err, errTooLarge) {
				code, status = "too_large", http.StatusRequestEntityTooLarge
			}
			refuse(w, status, code, err.Error())
			return
		}
		if len(lb.Lines) > MaxBatchLines {
			refuse(w, http.StatusRequestEntityTooLarge, "too_large", "more than 1000 lines")
			return
		}
		b.Logs(lb.Lines)
		w.WriteHeader(http.StatusNoContent)
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		want := key()
		if len(want) == 0 {
			refuse(w, http.StatusUnauthorized, "no_key", "this slot has no launcher key")
			return
		}
		got, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		raw, err := hex.DecodeString(got)
		if !ok || err != nil || subtle.ConstantTimeCompare(raw, want) != 1 {
			refuse(w, http.StatusUnauthorized, "bad_key", "the launcher key is missing or wrong")
			return
		}
		mux.ServeHTTP(w, r)
	})
}

var errTooLarge = errors.New("the body is too large")

func decode(r *http.Request, limit int64, v any) error {
	body, err := io.ReadAll(io.LimitReader(r.Body, limit+1))
	if err != nil {
		return err
	}
	if int64(len(body)) > limit {
		return errTooLarge
	}
	return json.Unmarshal(body, v)
}

func refuse(w http.ResponseWriter, status int, code, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(Error{Code: code, Message: msg})
}
