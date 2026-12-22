package crewcli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestAgentSendPolicy(t *testing.T) {
	previous := DriverURLs
	t.Cleanup(func() { DriverURLs = previous })
	sends := make(chan SendRequest, 1)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/sessions", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"sessions":[]}`)
	})
	mux.HandleFunc("POST /v1/send", func(w http.ResponseWriter, r *http.Request) {
		var req SendRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		sends <- req
		fmt.Fprint(w, `{"message_id":"test"}`)
	})
	driver := httptest.NewServer(mux)
	defer driver.Close()
	t.Setenv("CREW_DRIVER_URLS", "test="+driver.URL)

	for _, tc := range []struct {
		flags []string
		want  string
	}{
		{nil, "next_step"},
		{[]string{"--as", "project.lead"}, "next_step"},
		{[]string{"--policy", "next_turn"}, "next_turn"},
		{[]string{"--policy=no_wake"}, "no_wake"},
		{[]string{"--policy=next_step"}, "next_step"},
	} {
		args := append([]string{"send"}, tc.flags...)
		args = append(args, "--to", "s/peer", "message")
		var stdout, stderr bytes.Buffer
		if code := Main(context.Background(), args, "sender", driver.URL, strings.NewReader(""), &stdout, &stderr); code != 0 {
			t.Fatalf("%v exited %d: %s", args, code, stderr.String())
		}
		if got := (<-sends).Policy; got != tc.want {
			t.Errorf("%v sent policy %q, want %q", args, got, tc.want)
		}
	}
}
