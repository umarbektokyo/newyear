package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func testApp(t *testing.T) *app {
	return &app{
		people: []string{"A", "B", "C"}, questions: []string{"q1", "q2"}, dataDir: t.TempDir(),
		players: map[string]string{}, fails: map[string][]time.Time{}, gamePin: "123456", token: "tok",
	}
}

func TestResultsHiddenUntilReveal(t *testing.T) {
	a := testApp(t)
	a.started = true
	a.newRoundLocked("who?")
	a.rounds[0].Votes["v1"] = "A"
	a.rounds[0].Votes["v2"] = "A"
	a.rounds[0].Votes["v3"] = "B"
	s := a.stateLocked("v1", false)
	if len(s.Results) != 0 || s.Total != 3 || s.MyVote != "A" || s.Phase != "vote" {
		t.Fatalf("before reveal: %+v", s)
	}
	a.rounds[0].Revealed = true
	s = a.stateLocked("v1", false)
	if len(s.Results) != 3 || s.Results[0].Name != "A" || s.Results[0].Votes != 2 || s.Phase != "reveal" {
		t.Fatalf("after reveal: %+v", s.Results)
	}
	if len(s.Summary) == 0 || s.Summary[0].Name != "A" || s.Summary[0].Wins != 1 {
		t.Fatalf("summary: %+v", s.Summary)
	}
}

func TestLobbyHidesQuestion(t *testing.T) {
	a := testApp(t)
	a.newRoundLocked("secret question")
	s := a.stateLocked("v1", false)
	if s.Phase != "lobby" || s.Question != "" {
		t.Fatalf("lobby leaked the question: %+v", s)
	}
}

func TestPinOnlyForHost(t *testing.T) {
	a := testApp(t)
	a.newRoundLocked("")
	if a.stateLocked("v1", false).Pin != "" || a.stateLocked("v1", false).Players == nil {
		t.Fatal("players must be [] and the pin must not leak to players")
	}
	if a.stateLocked("", true).Pin != "123456" {
		t.Fatal("host should see the pin")
	}
}

func TestTieGivesBothAWin(t *testing.T) {
	a := testApp(t)
	a.started = true
	a.newRoundLocked("who?")
	a.rounds[0].Votes["v1"] = "A"
	a.rounds[0].Votes["v2"] = "B"
	a.rounds[0].Revealed = true
	s := a.stateLocked("", false)
	if s.Summary[0].Wins != 1 || s.Summary[1].Wins != 1 {
		t.Fatalf("tie: %+v", s.Summary)
	}
}

func TestQuestionsDontRepeatUntilExhausted(t *testing.T) {
	a := testApp(t)
	a.newRoundLocked("")
	a.newRoundLocked("")
	if a.rounds[0].Question == a.rounds[1].Question {
		t.Fatal("repeated a question too early")
	}
}

func TestEmptyListsAreNotNull(t *testing.T) {
	a := testApp(t)
	a.newRoundLocked("")
	s := a.stateLocked("", false)
	if s.Results == nil || s.Summary == nil || s.Players == nil {
		t.Fatal("lists must be [] not null")
	}
}

func call(h http.HandlerFunc, body any, cookie *http.Cookie) *httptest.ResponseRecorder {
	b, _ := json.Marshal(body)
	r := httptest.NewRequest("POST", "/", bytes.NewReader(b))
	if cookie != nil {
		r.AddCookie(cookie)
	}
	w := httptest.NewRecorder()
	h(w, r)
	return w
}

func TestJoinAndVoteFlow(t *testing.T) {
	a := testApp(t)
	a.newRoundLocked("who?")
	id := "voter-0001-aaaa"

	if w := call(a.handleJoin, map[string]string{"pin": "000000", "voter": id, "nick": "Zed"}, nil); w.Code != 401 {
		t.Fatalf("wrong pin should be 401, got %d", w.Code)
	}
	if w := call(a.handleJoin, map[string]string{"pin": "123456", "voter": id, "nick": "  "}, nil); w.Code != 400 {
		t.Fatalf("blank nick should be 400, got %d", w.Code)
	}
	if w := call(a.handleJoin, map[string]string{"pin": "123456", "voter": id, "nick": "Zed"}, nil); w.Code != 200 {
		t.Fatalf("join: %d %s", w.Code, w.Body)
	}
	if w := call(a.handleJoin, map[string]string{"pin": "123456", "voter": "voter-0002-bbbb", "nick": "zed"}, nil); w.Code != 409 {
		t.Fatalf("duplicate nick (any case) should be 409, got %d", w.Code)
	}
	// voting before the host starts is refused
	if w := call(a.handleVote, map[string]string{"voter": id, "name": "A"}, nil); w.Code != 409 {
		t.Fatalf("vote in lobby should be 409, got %d", w.Code)
	}
	a.started = true
	if w := call(a.handleVote, map[string]string{"voter": "stranger-0000-zz", "name": "A"}, nil); w.Code != 403 {
		t.Fatalf("vote without joining should be 403, got %d", w.Code)
	}
	if w := call(a.handleVote, map[string]string{"voter": id, "name": "Nobody"}, nil); w.Code != 400 {
		t.Fatalf("unknown person should be 400, got %d", w.Code)
	}
	if w := call(a.handleVote, map[string]string{"voter": id, "name": "B"}, nil); w.Code != 200 {
		t.Fatalf("vote: %d", w.Code)
	}
	call(a.handleVote, map[string]string{"voter": id, "name": "C"}, nil) // change of mind
	if got := a.rounds[0].Votes[id]; got != "C" {
		t.Fatalf("revote should replace, got %q", got)
	}
	a.rounds[0].Revealed = true
	if w := call(a.handleVote, map[string]string{"voter": id, "name": "A"}, nil); w.Code != 409 {
		t.Fatalf("vote after reveal should be 409, got %d", w.Code)
	}
}

func TestJoinThrottle(t *testing.T) {
	a := testApp(t)
	a.newRoundLocked("")
	for i := 0; i < 10; i++ {
		call(a.handleJoin, map[string]string{"pin": "bad", "voter": "voter-0001-aaaa", "nick": "Z"}, nil)
	}
	if w := call(a.handleJoin, map[string]string{"pin": "123456", "voter": "voter-0001-aaaa", "nick": "Z"}, nil); w.Code != 429 {
		t.Fatalf("expected lockout 429, got %d", w.Code)
	}
}

func TestHostEndpointsNeedCookie(t *testing.T) {
	a := testApp(t)
	a.newRoundLocked("")
	h := a.hostOnly(a.handleStart)
	if w := call(h, nil, nil); w.Code != 401 {
		t.Fatalf("no cookie: %d", w.Code)
	}
	if w := call(h, nil, &http.Cookie{Name: "host", Value: "tok"}); w.Code != 200 || !a.started {
		t.Fatalf("with cookie: %d started=%v", w.Code, a.started)
	}
}

func TestResetBackToLobbyKeepsPlayers(t *testing.T) {
	a := testApp(t)
	a.players["v1"] = "Zed"
	a.started = true
	a.newRoundLocked("x")
	call(a.hostOnly(a.handleReset), nil, &http.Cookie{Name: "host", Value: "tok"})
	if a.started || len(a.rounds) != 1 || a.players["v1"] != "Zed" {
		t.Fatalf("reset: started=%v rounds=%d players=%v", a.started, len(a.rounds), a.players)
	}
}
