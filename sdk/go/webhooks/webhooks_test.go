package webhooks

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

type sample struct {
	Name, Signature, Body string
	Secrets               []string
	Now                   int64
	Problem, ID           string
}

func samples(t *testing.T) []sample {
	t.Helper()
	b, err := os.ReadFile("../../testdata/webhooks.json")
	if err != nil {
		t.Fatal(err)
	}
	var f struct{ Cases []sample }
	if err := json.Unmarshal(b, &f); err != nil {
		t.Fatal(err)
	}
	if len(f.Cases) == 0 {
		t.Fatal("no samples")
	}
	return f.Cases
}

// TestSamples: the signed requests the Web SDK's test reads too, so both judge a request alike.
func TestSamples(t *testing.T) {
	want := map[string]error{"signature": ErrSignature, "age": ErrAge, "body": ErrBody}
	for _, c := range samples(t) {
		t.Run(c.Name, func(t *testing.T) {
			err := VerifyAt(time.Unix(c.Now, 0), c.Signature, []byte(c.Body), c.Secrets...)
			var e *Event
			if err == nil {
				e, err = Parse([]byte(c.Body))
			}
			if !errors.Is(err, want[c.Problem]) {
				t.Fatalf("%v, want %v", err, want[c.Problem])
			}
			if c.Problem == "" && e.ID != c.ID {
				t.Errorf("event %q, want %q", e.ID, c.ID)
			}
			for _, s := range c.Secrets {
				if err != nil && s != "" && strings.Contains(err.Error(), s) {
					t.Error("the error holds the secret")
				}
			}
		})
	}
}

// TestRead: a request as a handler gets it, its match, and a body too large to read.
func TestRead(t *testing.T) {
	c := samples(t)[0]
	r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(c.Body))
	r.Header.Set(SignatureHeader, c.Signature)
	if _, err := Read(r, c.Secrets...); !errors.Is(err, ErrAge) { // the sample is of a day long past or to come
		t.Errorf("an old request: %v", err)
	}
	e, err := Parse([]byte(c.Body))
	if err != nil {
		t.Fatal(err)
	}
	var m Match
	if err := e.Into(&m); err != nil {
		t.Fatal(err)
	}
	if e.Type != MatchEnded || m.DurationSeconds != 462 || len(m.Players) != 2 || *m.Players[1].Team != 1 || m.EndedAt.Sub(m.StartedAt) != 462*time.Second {
		t.Errorf("%+v", m)
	}
	r = httptest.NewRequest(http.MethodPost, "/", strings.NewReader(strings.Repeat("x", MaxBody+1)))
	if _, err := Read(r, c.Secrets...); !errors.Is(err, ErrBody) {
		t.Errorf("a body too large: %v", err)
	}
}
