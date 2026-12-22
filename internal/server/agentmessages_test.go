package server_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/max-zit/backupzit/internal/agent"
)

// TestAgentMessages: management tools leave a request for a restore
// stick, its agent hands it to the stick's tools and answers with the next
// poll; the tools' state comes with the polls.
func TestAgentMessages(t *testing.T) {
	e := setup(t)
	ctx := e.ctx
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	op := apiToken(t, admin, "operator")
	view := apiToken(t, admin, "viewer")

	token, _, _ := e.store.CreateEnrollmentToken(ctx, time.Hour)
	cfg, err := agent.EnrollRecovery(ctx, e.ts.URL, token, e.fp, "test")
	if err != nil {
		t.Fatal(err)
	}
	a := agent.New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)), "test")
	a.Tools = func() json.RawMessage { return json.RawMessage(`{"v":1,"disks":[{"number":0,"serial":"WD-1"}]}`) }
	got := make(chan string, 1)
	a.HandleMessage = func(ctx context.Context, body json.RawMessage) json.RawMessage {
		got <- string(body)
		return json.RawMessage(`{"ok":true,"summary":["Platte 0 wird gelesen"]}`)
	}
	iv, err := a.PollOnce(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if iv > 5*time.Second {
		t.Errorf("restore stick polls every %v", iv)
	}
	agents, _ := e.store.ListAgents(ctx)
	id := agents[0].ID
	if _, out := apiCall(t, e, view, "GET", fmt.Sprintf("/api/v1/agents/%d", id)); !strings.Contains(out, `"tools":{"v":1`) {
		t.Fatalf("tools state missing: %s", out)
	}

	if code, _ := apiPost(t, e, view, fmt.Sprintf("/api/v1/agents/%d/messages", id), `{"body":{"op":"check"}}`); code != 403 {
		t.Errorf("viewer sent a message: %d", code)
	}
	if code, _ := apiPost(t, e, op, fmt.Sprintf("/api/v1/agents/%d/messages", id), `{"body":"x"}`); code != 400 {
		t.Errorf("no object accepted: %d", code)
	}
	code, out := apiPost(t, e, op, fmt.Sprintf("/api/v1/agents/%d/messages", id), `{"body":{"op":"check","plan":"{}"}}`)
	var m struct {
		ID int64 `json:"id"`
	}
	json.Unmarshal([]byte(out), &m)
	if code != 202 || m.ID == 0 {
		t.Fatalf("message: %d %s", code, out)
	}
	state := func() string {
		_, out := apiCall(t, e, op, "GET", fmt.Sprintf("/api/v1/agents/%d/messages/%d", id, m.ID))
		return out
	}
	if s := state(); !strings.Contains(s, `"state":"waiting"`) {
		t.Fatalf("before the poll: %s", s)
	}
	if _, err := a.PollOnce(ctx); err != nil { // picks the request up
		t.Fatal(err)
	}
	select {
	case b := <-got:
		if !strings.Contains(b, `"op":"check"`) {
			t.Fatalf("body %s", b)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("request not handed to the tools")
	}
	time.Sleep(200 * time.Millisecond)
	if _, err := a.PollOnce(ctx); err != nil { // sends the answer
		t.Fatal(err)
	}
	if s := state(); !strings.Contains(s, `"state":"answered"`) || !strings.Contains(s, "Platte 0 wird gelesen") {
		t.Fatalf("answer: %s", s)
	}
	if _, err := a.PollOnce(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case <-got:
		t.Fatal("request handed out twice")
	default:
	}
}

// TestStickClaims: the stick creator fetches a medium once with its code.
func TestStickClaims(t *testing.T) {
	e := setup(t)
	admin := newClient(t, e)
	admin.login("admin", "admin-pass-123")
	op := apiToken(t, admin, "operator")
	id := strings.Repeat("ab", 32)
	exp := time.Now().Add(30 * time.Minute).UTC().Format(time.RFC3339)
	if code, out := apiPost(t, e, op, "/api/v1/stick-claims", `{"id":"`+id+`","blob":"c2VjcmV0","expires_at":"`+exp+`"}`); code != 202 {
		t.Fatalf("put: %d %s", code, out)
	}
	// a technician stick's medium carries the remote maintenance agent: MBs
	big := base64.StdEncoding.EncodeToString(make([]byte, 8<<20))
	if code, out := apiPost(t, e, op, "/api/v1/stick-claims", `{"id":"`+strings.Repeat("ef", 32)+`","blob":"`+big+`","expires_at":"`+exp+`"}`); code != 202 {
		t.Fatalf("big medium: %d %.200s", code, out)
	}
	if code, _ := apiPost(t, e, op, "/api/v1/stick-claims", `{"id":"x","blob":"c2VjcmV0","expires_at":"`+exp+`"}`); code != 400 {
		t.Errorf("bad id accepted: %d", code)
	}
	take := func(id string) (int, string) {
		resp, err := e.ts.Client().Post(e.ts.URL+"/api/agent/stick-claim", "application/json", strings.NewReader(`{"id":"`+id+`"}`))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	if code, out := take(id); code != 200 || !strings.Contains(out, `"blob":"c2VjcmV0"`) {
		t.Fatalf("take: %d %s", code, out)
	}
	if code, _ := take(id); code != 404 {
		t.Errorf("taken twice: %d", code)
	}
	limited := false
	for i := 0; i < 12; i++ {
		if code, _ := take(strings.Repeat("cd", 32)); code == 429 {
			limited = true
		}
	}
	if !limited {
		t.Error("no rate limit")
	}
}
