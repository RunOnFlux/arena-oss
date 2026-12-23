package mockagent

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestRecorderHelloed: a hello is known from the moment it comes in. An agent that asked Observed while it served one
// took the game for one it had not seen, and restarted it in the middle of its check.
func TestRecorderHelloed(t *testing.T) {
	r := &Recorder{}
	h := r.Wrap(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		if len(r.Observed().Hellos) != 0 || !r.Helloed() {
			t.Errorf("while it is served: observed %d, helloed %v", len(r.Observed().Hellos), r.Helloed())
		}
	}))
	if r.Helloed() {
		t.Error("helloed before a hello")
	}
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/v1/hello", strings.NewReader(`{"contract":"1.3","level":1}`)))
	if len(r.Observed().Hellos) != 1 {
		t.Error("the hello was not recorded")
	}
}
