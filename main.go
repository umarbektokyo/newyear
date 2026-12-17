// Most likely to… — a tiny live voting game for parties, Kahoot-style:
// the host shows a game PIN, players join with the PIN and a nickname,
// the host starts, everyone votes on "who is most likely to…", the host reveals.
// One binary, embedded UI, state kept in memory and saved to data/state.json.
package main

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"embed"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io/fs"
	"log"
	mrand "math/rand/v2"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	_ "time/tzdata"
)

//go:embed static
var staticFS embed.FS

//go:embed questions.txt
var defQuestions string

//go:embed people.txt
var defPeople string

// Round is one question and the votes it got (voter id -> person name).
type Round struct {
	Question string            `json:"question"`
	Votes    map[string]string `json:"votes"`
	Revealed bool              `json:"revealed"`
}

type persisted struct {
	Rounds  []Round           `json:"rounds"`
	Players map[string]string `json:"players"` // voter id -> nickname
	Started bool              `json:"started"`
}

type Result struct {
	Name  string `json:"name"`
	Votes int    `json:"votes"`
}

type SumRow struct {
	Name  string `json:"name"`
	Wins  int    `json:"wins"`
	Votes int    `json:"votes"`
}

type StateResp struct {
	Phase       string   `json:"phase"` // lobby | vote | reveal
	Round       int      `json:"round"`
	Question    string   `json:"question"` // empty in the lobby
	Revealed    bool     `json:"revealed"`
	Total       int      `json:"total"` // votes in this round
	MyVote      string   `json:"myVote"`
	People      []string `json:"people"`
	Results     []Result `json:"results"` // empty until revealed
	Summary     []SumRow `json:"summary"`
	Played      int      `json:"played"`
	Joined      bool     `json:"joined"`
	Nick        string   `json:"nick"`
	PlayerCount int      `json:"playerCount"`
	Players     []string `json:"players"` // host only
	Pin         string   `json:"pin"`     // host only
}

type app struct {
	mu        sync.Mutex
	rounds    []Round
	players   map[string]string
	started   bool
	people    []string
	questions []string
	token     string
	gamePin   string
	demo      bool
	dataDir   string
	port      string
	fails     map[string][]time.Time
}

func main() {
	health := flag.Bool("healthcheck", false, "probe /healthz and exit")
	flag.Parse()
	loadDotEnv(".env")

	port := env("PORT", "8080")
	if *health {
		c := http.Client{Timeout: 3 * time.Second}
		r, err := c.Get("http://127.0.0.1:" + port + "/healthz")
		if err != nil || r.StatusCode != 200 {
			os.Exit(1)
		}
		return
	}

	a := &app{
		demo:    env("DEMO", "") == "1",
		dataDir: env("DATA_DIR", "data"),
		port:    port,
		fails:   map[string][]time.Time{},
		players: map[string]string{},
	}
	if err := os.MkdirAll(a.dataDir, 0o700); err != nil {
		log.Fatal(err)
	}
	a.people = loadLines(filepath.Join(a.dataDir, "people.txt"), defPeople)
	a.questions = loadLines(filepath.Join(a.dataDir, "questions.txt"), defQuestions)
	if len(a.people) == 0 || len(a.questions) == 0 {
		log.Fatal("people and questions must not be empty")
	}

	pin := env("HOST_PIN", "")
	if pin == "" {
		if a.demo {
			pin = "demo"
		} else {
			pin = randomDigits(6)
			log.Printf("HOST_PIN not set; using a random one for this run: %s", pin)
		}
	}
	sum := sha256.Sum256([]byte("mlt:" + pin))
	a.token = hex.EncodeToString(sum[:])

	a.gamePin = env("GAME_PIN", "")
	if a.gamePin == "" {
		a.gamePin = randomDigits(6)
	}

	a.load()
	a.mu.Lock()
	if len(a.rounds) == 0 {
		a.newRoundLocked("")
	}
	if a.demo && len(a.players) == 0 {
		a.addDemoPlayersLocked()
	}
	a.mu.Unlock()

	mux := http.NewServeMux()
	sub, _ := fs.Sub(staticFS, "static")
	files := http.FileServer(http.FS(sub))
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("ok")) })
	mux.HandleFunc("GET /host", func(w http.ResponseWriter, r *http.Request) { serveFile(w, sub, "host.html") })
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) { serveFile(w, sub, "index.html") })
	mux.Handle("GET /static/", http.StripPrefix("/static/", files))
	mux.HandleFunc("GET /api/state", a.handleState)
	mux.HandleFunc("POST /api/join", a.handleJoin)
	mux.HandleFunc("POST /api/vote", a.handleVote)
	mux.HandleFunc("GET /api/info", a.handleInfo)
	mux.HandleFunc("POST /api/host/login", a.handleLogin)
	mux.HandleFunc("POST /api/host/logout", a.hostOnly(a.handleLogout))
	mux.HandleFunc("POST /api/host/start", a.hostOnly(a.handleStart))
	mux.HandleFunc("POST /api/host/reveal", a.hostOnly(a.handleReveal))
	mux.HandleFunc("POST /api/host/next", a.hostOnly(a.handleNext))
	mux.HandleFunc("POST /api/host/skip", a.hostOnly(a.handleSkip))
	mux.HandleFunc("POST /api/host/question", a.hostOnly(a.handleQuestion))
	mux.HandleFunc("POST /api/host/reset", a.hostOnly(a.handleReset))

	log.Printf("listening on :%s (demo=%v) — players open %s, host opens /host", port, a.demo, a.joinURL())
	log.Fatal(http.ListenAndServe(":"+port, noStore(mux)))
}

// ---------- state helpers (callers hold a.mu) ----------

func (a *app) pickQuestionLocked() string {
	used := map[string]bool{}
	for _, r := range a.rounds {
		used[r.Question] = true
	}
	var free []string
	for _, q := range a.questions {
		if !used[q] {
			free = append(free, q)
		}
	}
	if len(free) == 0 { // everything asked once: start over
		free = a.questions
	}
	return free[mrand.IntN(len(free))]
}

func (a *app) newRoundLocked(q string) {
	if q == "" {
		q = a.pickQuestionLocked()
	}
	r := Round{Question: q, Votes: map[string]string{}}
	if a.demo { // fake crowd so the UI can be tried alone
		fav := a.people[mrand.IntN(len(a.people))]
		for id := range a.players {
			if !strings.HasPrefix(id, "demo-") {
				continue
			}
			n := fav
			if mrand.IntN(3) == 0 {
				n = a.people[mrand.IntN(len(a.people))]
			}
			r.Votes[id] = n
		}
	}
	a.rounds = append(a.rounds, r)
	a.saveLocked()
}

func (a *app) addDemoPlayersLocked() {
	for i, n := range []string{"Alex", "Sam", "Mia", "Leo", "Ivy", "Max", "Zoe", "Kai", "Eli"} {
		a.players[fmt.Sprintf("demo-%d", i)] = n
	}
}

func countVotes(r Round) map[string]int {
	c := map[string]int{}
	for _, n := range r.Votes {
		c[n]++
	}
	return c
}

func (a *app) stateLocked(voter string, host bool) StateResp {
	cur := a.rounds[len(a.rounds)-1]
	nick, joined := a.players[voter]
	s := StateResp{
		Round: len(a.rounds), Revealed: cur.Revealed, Total: len(cur.Votes),
		MyVote: cur.Votes[voter], People: a.people, Results: []Result{}, Summary: []SumRow{},
		Joined: joined, Nick: nick, PlayerCount: len(a.players), Players: []string{},
	}
	switch {
	case !a.started:
		s.Phase = "lobby"
		s.Total = 0
		s.MyVote = ""
	case cur.Revealed:
		s.Phase = "reveal"
		s.Question = cur.Question
	default:
		s.Phase = "vote"
		s.Question = cur.Question
	}
	if host {
		s.Pin = a.gamePin
		for _, n := range a.players {
			s.Players = append(s.Players, n)
		}
		sort.Strings(s.Players)
	}
	if cur.Revealed && a.started {
		c := countVotes(cur)
		for _, p := range a.people {
			s.Results = append(s.Results, Result{p, c[p]})
		}
		sort.SliceStable(s.Results, func(i, j int) bool { return s.Results[i].Votes > s.Results[j].Votes })
	}
	wins, votes := map[string]int{}, map[string]int{}
	for _, r := range a.rounds {
		if !r.Revealed {
			continue
		}
		s.Played++
		c := countVotes(r)
		best := 0
		for _, v := range c {
			if v > best {
				best = v
			}
		}
		for n, v := range c {
			votes[n] += v
			if v == best && best > 0 {
				wins[n]++
			}
		}
	}
	for _, p := range a.people {
		if wins[p] > 0 || votes[p] > 0 {
			s.Summary = append(s.Summary, SumRow{p, wins[p], votes[p]})
		}
	}
	sort.SliceStable(s.Summary, func(i, j int) bool {
		if s.Summary[i].Wins != s.Summary[j].Wins {
			return s.Summary[i].Wins > s.Summary[j].Wins
		}
		return s.Summary[i].Votes > s.Summary[j].Votes
	})
	return s
}

func (a *app) saveLocked() {
	b, err := json.Marshal(persisted{Rounds: a.rounds, Players: a.players, Started: a.started})
	if err != nil {
		return
	}
	p := filepath.Join(a.dataDir, "state.json")
	if os.WriteFile(p+".tmp", b, 0o600) == nil {
		os.Rename(p+".tmp", p)
	}
}

func (a *app) load() {
	b, err := os.ReadFile(filepath.Join(a.dataDir, "state.json"))
	if err != nil {
		return
	}
	var p persisted
	if json.Unmarshal(b, &p) != nil {
		return
	}
	for i := range p.Rounds {
		if p.Rounds[i].Votes == nil {
			p.Rounds[i].Votes = map[string]string{}
		}
	}
	if p.Players == nil {
		p.Players = map[string]string{}
	}
	a.rounds, a.players, a.started = p.Rounds, p.Players, p.Started
}

// ---------- handlers ----------

func (a *app) handleState(w http.ResponseWriter, r *http.Request) {
	host := a.isHost(r)
	a.mu.Lock()
	s := a.stateLocked(r.URL.Query().Get("voter"), host)
	a.mu.Unlock()
	writeJSON(w, 200, s)
}

// tooManyTries counts failures per client and key; callers add a failure with addFail.
func (a *app) tooManyTries(key string, limit int) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	recent := []time.Time{}
	for _, t := range a.fails[key] {
		if time.Since(t) < time.Minute {
			recent = append(recent, t)
		}
	}
	a.fails[key] = recent
	return len(recent) >= limit
}

func (a *app) addFail(key string) {
	a.mu.Lock()
	a.fails[key] = append(a.fails[key], time.Now())
	a.mu.Unlock()
}

func clientIP(r *http.Request) string {
	if f := r.Header.Get("CF-Connecting-IP"); f != "" { // behind the Cloudflare tunnel
		return f
	}
	ip, _, _ := net.SplitHostPort(r.RemoteAddr)
	return ip
}

func (a *app) handleJoin(w http.ResponseWriter, r *http.Request) {
	key := "join:" + clientIP(r)
	if a.tooManyTries(key, 10) {
		writeJSON(w, 429, map[string]string{"error": "too many tries, wait a minute"})
		return
	}
	var in struct{ Pin, Voter, Nick string }
	if !readJSON(w, r, &in) || len(in.Voter) < 8 || len(in.Voter) > 64 {
		http.Error(w, "bad request", 400)
		return
	}
	if subtle.ConstantTimeCompare([]byte(strings.TrimSpace(in.Pin)), []byte(a.gamePin)) != 1 {
		a.addFail(key)
		writeJSON(w, 401, map[string]string{"error": "wrong game PIN"})
		return
	}
	nick := strings.Join(strings.Fields(in.Nick), " ")
	if n := len([]rune(nick)); n < 1 || n > 16 {
		writeJSON(w, 400, map[string]string{"error": "nickname must be 1–16 characters"})
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	for id, n := range a.players {
		if id != in.Voter && strings.EqualFold(n, nick) {
			writeJSON(w, 409, map[string]string{"error": "that nickname is taken"})
			return
		}
	}
	a.players[in.Voter] = nick
	a.saveLocked()
	writeJSON(w, 200, a.stateLocked(in.Voter, false))
}

func (a *app) handleVote(w http.ResponseWriter, r *http.Request) {
	var in struct{ Voter, Name string }
	if !readJSON(w, r, &in) || len(in.Voter) < 8 || len(in.Voter) > 64 {
		http.Error(w, "bad request", 400)
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if _, ok := a.players[in.Voter]; !ok {
		writeJSON(w, 403, map[string]string{"error": "join the game first"})
		return
	}
	cur := &a.rounds[len(a.rounds)-1]
	if !a.started || cur.Revealed {
		writeJSON(w, 409, map[string]string{"error": "voting is closed"})
		return
	}
	ok := false
	for _, p := range a.people {
		ok = ok || p == in.Name
	}
	if !ok {
		http.Error(w, "unknown person", 400)
		return
	}
	cur.Votes[in.Voter] = in.Name
	a.saveLocked()
	writeJSON(w, 200, a.stateLocked(in.Voter, false))
}

func (a *app) handleInfo(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, map[string]any{"host": a.isHost(r), "demo": a.demo})
}

func (a *app) handleLogin(w http.ResponseWriter, r *http.Request) {
	key := "host:" + clientIP(r)
	if a.tooManyTries(key, 5) {
		writeJSON(w, 429, map[string]string{"error": "too many tries, wait a minute"})
		return
	}
	var in struct{ Pin string }
	if !readJSON(w, r, &in) {
		http.Error(w, "bad request", 400)
		return
	}
	sum := sha256.Sum256([]byte("mlt:" + in.Pin))
	if subtle.ConstantTimeCompare([]byte(hex.EncodeToString(sum[:])), []byte(a.token)) != 1 {
		a.addFail(key)
		writeJSON(w, 401, map[string]string{"error": "wrong PIN"})
		return
	}
	http.SetCookie(w, &http.Cookie{Name: "host", Value: a.token, Path: "/", HttpOnly: true,
		SameSite: http.SameSiteLaxMode, Secure: r.Header.Get("X-Forwarded-Proto") == "https", MaxAge: 30 * 24 * 3600})
	writeJSON(w, 200, map[string]bool{"ok": true})
}

func (a *app) handleLogout(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{Name: "host", Value: "", Path: "/", MaxAge: -1})
	writeJSON(w, 200, map[string]bool{"ok": true})
}

func (a *app) hostState(f func()) StateResp {
	a.mu.Lock()
	defer a.mu.Unlock()
	f()
	a.saveLocked()
	return a.stateLocked("", true)
}

func (a *app) handleStart(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, a.hostState(func() { a.started = true }))
}

func (a *app) handleReveal(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, a.hostState(func() {
		if a.started {
			a.rounds[len(a.rounds)-1].Revealed = true
		}
	}))
}

func (a *app) handleNext(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, a.hostState(func() { a.newRoundLocked("") }))
}

// Skip drops the current round if nobody has seen results yet, then asks a new one.
func (a *app) handleSkip(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, a.hostState(func() {
		if !a.rounds[len(a.rounds)-1].Revealed {
			a.rounds = a.rounds[:len(a.rounds)-1]
		}
		a.newRoundLocked("")
	}))
}

func (a *app) handleQuestion(w http.ResponseWriter, r *http.Request) {
	var in struct{ Text string }
	if !readJSON(w, r, &in) {
		http.Error(w, "bad request", 400)
		return
	}
	t := strings.TrimSpace(in.Text)
	if t == "" || len([]rune(t)) > 140 {
		writeJSON(w, 400, map[string]string{"error": "question must be 1–140 characters"})
		return
	}
	writeJSON(w, 200, a.hostState(func() {
		if !a.rounds[len(a.rounds)-1].Revealed {
			a.rounds = a.rounds[:len(a.rounds)-1]
		}
		a.newRoundLocked(t)
	}))
}

// Reset starts a fresh game: scores and rounds are cleared, players stay joined, back to the lobby.
func (a *app) handleReset(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, a.hostState(func() {
		a.rounds = nil
		a.started = false
		a.newRoundLocked("")
	}))
}

// ---------- small utilities ----------

func (a *app) isHost(r *http.Request) bool {
	c, err := r.Cookie("host")
	return err == nil && subtle.ConstantTimeCompare([]byte(c.Value), []byte(a.token)) == 1
}

func (a *app) hostOnly(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !a.isHost(r) {
			writeJSON(w, 401, map[string]string{"error": "host only"})
			return
		}
		h(w, r)
	}
}

func (a *app) joinURL() string {
	ip := "localhost"
	if c, err := net.Dial("udp", "8.8.8.8:80"); err == nil { // no packets are sent; just picks the LAN interface
		ip = c.LocalAddr().(*net.UDPAddr).IP.String()
		c.Close()
	}
	return "http://" + ip + ":" + a.port
}

func serveFile(w http.ResponseWriter, fsys fs.FS, name string) {
	b, err := fs.ReadFile(fsys, name)
	if err != nil {
		http.NotFound(w, nil)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Write(b)
}

func noStore(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		h.ServeHTTP(w, r)
	})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func readJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	return json.NewDecoder(r.Body).Decode(v) == nil
}

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func loadLines(path, def string) []string {
	text := def
	if b, err := os.ReadFile(path); err == nil {
		text = string(b)
	}
	var out []string
	for _, l := range strings.Split(text, "\n") {
		l = strings.TrimSpace(l)
		if l != "" && !strings.HasPrefix(l, "#") {
			out = append(out, l)
		}
	}
	return out
}

func loadDotEnv(path string) {
	b, err := os.ReadFile(path)
	if err != nil {
		return
	}
	for _, l := range strings.Split(string(b), "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(l), "=")
		if ok && !strings.HasPrefix(k, "#") && os.Getenv(k) == "" {
			os.Setenv(k, strings.Trim(v, `"'`))
		}
	}
}

func randomDigits(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	for i := range b {
		b[i] = '0' + b[i]%10
	}
	return string(b)
}
