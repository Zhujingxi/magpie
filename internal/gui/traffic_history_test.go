package gui

import (
	"database/sql"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func historyFixture(t *testing.T) *sql.DB {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MAGPIE_TRAFFIC_DIR", dir)
	t.Setenv("MAGPIE_TRAFFIC_KEY_IDS", "desktop")
	t.Setenv("MAGPIE_TRAFFIC_USER", "owner")
	t.Setenv("MAGPIE_TRAFFIC_PROXY", "192.0.2.5")
	path := filepath.Join(dir, "traffic.sqlite")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	_, err = db.Exec(`CREATE TABLE requests(id INTEGER PRIMARY KEY, started TEXT, caller TEXT, session TEXT,
	 agent TEXT DEFAULT 'agent', model TEXT DEFAULT 'model', provider TEXT DEFAULT 'vendor',
	 http_status INTEGER DEFAULT 200, partial INTEGER DEFAULT 0,input_tokens INTEGER DEFAULT 10,
	 output_tokens INTEGER DEFAULT 5,cache_read INTEGER DEFAULT 3,cache_write INTEGER DEFAULT 1,reasoning_tokens INTEGER DEFAULT 2);
	CREATE TABLE parts(request_id INTEGER,position INTEGER,output INTEGER,message_id INTEGER,PRIMARY KEY(request_id,position)) WITHOUT ROWID;
	CREATE TABLE messages(id INTEGER PRIMARY KEY,role TEXT,kind TEXT,text TEXT,tool TEXT DEFAULT '',tool_id TEXT DEFAULT '');
	INSERT INTO requests (id,started,caller,session) VALUES
	 (1,'2026-01-01','desktop','one'),(2,'2026-01-02','desktop','one'),
	 (3,'2026-01-02','mac','one'),(4,'2026-01-02','desktop',''),(5,'2026-01-03','desktop','');
	UPDATE requests SET http_status=499,partial=1 WHERE id=2;
	INSERT INTO messages(id,role,kind,text) VALUES
	 (1,'user','text','测试 Me %_'),(2,'assistant','text','OK'),(3,'assistant','tool_use','query'),
	 (4,'tool','tool_result','found it'),(5,'assistant','text','<img src=x>'), (6,'user','text','hello');
	INSERT INTO parts VALUES
	 (1,0,0,1),(1,1,1,2),(1,2,1,3),
	 (2,0,0,1),(2,1,0,2),(2,2,0,3),(2,3,0,4),(2,4,0,1),(2,5,1,5),
	 (3,0,0,1),(4,0,0,6),(5,0,0,6);`)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0600); err != nil {
		t.Fatal(err)
	}
	return db
}

func TestTrafficHistoryOwner(t *testing.T) {
	historyFixture(t)
	h := webHandler("3430", "test-page", "", nil, webPageHandler(t, webHost{}, nil))
	do := func(peer, user, origin, cookie string, boot bool) *httptest.ResponseRecorder {
		r := httptest.NewRequest("POST", "https://example.org/api/traffic/history", strings.NewReader(`{"action":"list"}`))
		if boot {
			r = httptest.NewRequest("GET", "https://example.org/boot.js", nil)
		}
		r.RemoteAddr = peer + ":4321"
		r.Header.Set("Cookie", "magpie_web_3430="+cookie)
		r.Header.Set("Origin", origin)
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-Forwarded-For", "192.0.2.5")
		for _, name := range strings.Split(user, ",") {
			r.Header.Add("X-Home-User", name)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	for _, c := range []struct {
		peer, user, origin, cookie string
		ok                         bool
	}{
		{"192.0.2.5", "owner", "https://example.org", "test-page", true},
		{"192.0.2.6", "owner", "https://example.org", "test-page", false},
		{"192.0.2.5", "admin", "https://example.org", "test-page", false},
		{"192.0.2.5", "", "https://example.org", "test-page", false},
		{"192.0.2.5", "owner,admin", "https://example.org", "test-page", false},
		{"192.0.2.5", "owner", "https://example.org", "wrong", false},
		{"192.0.2.5", "owner", "https://elsewhere.org", "test-page", false},
		{"192.0.2.5", "owner", "", "test-page", false},
	} {
		w := do(c.peer, c.user, c.origin, c.cookie, false)
		if (w.Code == 200) != c.ok || !c.ok && strings.Contains(w.Body.String(), "desktop") {
			t.Fatalf("%+v: %d", c, w.Code)
		}
		if c.ok && !strings.Contains(w.Header().Get("Cache-Control"), "no-store") {
			t.Fatal("history cached")
		}
		if c.origin == "https://example.org" {
			boot := do(c.peer, c.user, c.origin, c.cookie, true)
			if strings.Contains(boot.Body.String(), `"trafficHistory":true`) != c.ok {
				t.Fatalf("boot %+v: %d", c, boot.Code)
			}
		}
	}
	for _, key := range []string{"MAGPIE_TRAFFIC_USER", "MAGPIE_TRAFFIC_PROXY", "MAGPIE_TRAFFIC_DIR", "MAGPIE_TRAFFIC_KEY_IDS"} {
		t.Run(key, func(t *testing.T) {
			t.Setenv(key, "")
			if do("192.0.2.5", "owner", "https://example.org", "test-page", false).Code == 200 {
				t.Fatal("allowed without " + key)
			}
		})
	}
}

func TestTrafficHistory(t *testing.T) {
	db := historyFixture(t)
	read := func(q historyQuery) any {
		t.Helper()
		v, err := readHistory(t.Context(), q)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	page := read(historyQuery{Action: "list"}).(historyList)
	if len(page.Items) != 4 || page.Items[0].ID != 5 || page.Items[3].ID != 2 {
		t.Fatal(page)
	}
	for _, c := range []struct {
		term, scope string
		count       int
	}{
		{"测试 me %_", "user", 2}, {"hello", "", 2}, {"%_", "assistant", 0}, {"OK", "assistant", 1},
		{"", "assistant", 2}, {"", "tool", 2}, {"query", "tool", 1}, {"found", "tool", 1}, {"query", "assistant", 0}, {"' OR 1=1", "", 0},
	} {
		got := read(historyQuery{Action: "list", Query: c.term, Scope: c.scope}).(historyList)
		if len(got.Items) != c.count {
			t.Fatalf("%+v: %+v", c, got)
		}
	}
	conv := read(historyQuery{Action: "read", Request: 2}).(conversationPage)
	if conv.Count != 2 || conv.Input != 20 || conv.Output != 10 || len(conv.Turns) != 2 {
		t.Fatal(conv)
	}
	last := conv.Turns[1]
	if !last.Partial || last.Status != 499 || len(last.Parts) != 3 || last.Parts[0].Role != "tool" || last.Parts[1].Role != "user" || last.Parts[2].Text != "<img src=x>" {
		t.Fatal(last)
	}
	if got := read(historyQuery{Action: "parts", Request: 2, Full: true}).(historyMessages); len(got.Parts) != 6 {
		t.Fatal(got)
	}
	if got := read(historyQuery{Action: "read", Request: 5}).(conversationPage); got.Count != 1 {
		t.Fatal(got)
	}
	_, err := db.Exec(`WITH RECURSIVE n(i) AS (VALUES(6) UNION ALL SELECT i+1 FROM n WHERE i<32)
	 INSERT INTO requests(id,started,caller,session) SELECT i,'2026-01-04','desktop','' FROM n;
	 INSERT INTO parts SELECT id,0,0,6 FROM requests WHERE id>=6;`)
	if err != nil {
		t.Fatal(err)
	}
	for _, term := range []string{"", "hello"} {
		seen := map[int64]bool{}
		q := historyQuery{Action: "list", Query: term}
		for {
			p := read(q).(historyList)
			for _, it := range p.Items {
				if seen[it.ID] {
					t.Fatal("repeated request", it.ID)
				}
				seen[it.ID] = true
			}
			if p.Before == 0 {
				break
			}
			q.Before, q.After = p.Before, p.After
		}
		if term == "" && len(seen) != 31 || term != "" && len(seen) != 29 {
			t.Fatal(term, len(seen))
		}
	}
	long := strings.Repeat("字", 33000)
	if _, err := db.Exec("UPDATE messages SET text=? WHERE id=6", long); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(read(historyQuery{Action: "text", Request: 4, Position: 0, Offset: 32768}))
	if err != nil || !strings.Contains(string(raw), long[32768*3:]) {
		t.Fatal("lost final chunk")
	}
}

func TestTrafficHistoryLongConversation(t *testing.T) {
	db := historyFixture(t)
	_, err := db.Exec(`WITH RECURSIVE n(i) AS (VALUES(10) UNION ALL SELECT i+1 FROM n WHERE i<28)
	  INSERT INTO requests(id,started,caller,session) SELECT i,'2026-01-05','desktop','long' FROM n;
	  WITH RECURSIVE n(i) AS (VALUES(0) UNION ALL SELECT i+1 FROM n WHERE i<112)
	  INSERT INTO parts SELECT 10,i,0,1 FROM n;`)
	if err != nil {
		t.Fatal(err)
	}
	read := func(q historyQuery) any {
		t.Helper()
		v, err := readHistory(t.Context(), q)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	match := 5
	first := read(historyQuery{Action: "read", Request: 10, Focus: &match}).(conversationPage)
	if first.Count != 19 || len(first.Turns) != 1 || first.Older != 0 || first.Newer != 10 {
		t.Fatal("wrong window at search hit")
	}
	start := first.Turns[0]
	if start.Parts[0].Position != match || start.Earlier != match || start.Later != match+historyParts {
		t.Fatal("wrong context at search hit")
	}
	earlier := read(historyQuery{Action: "parts", Request: 10, Full: true, Position: start.Earlier}).(historyMessages)
	if len(earlier.Parts) != match || earlier.Earlier != 0 || earlier.Later != 0 {
		t.Fatal("earlier context crossed the match")
	}
	for next := start.Later; next != 0; {
		page := read(historyQuery{Action: "parts", Request: 10, Full: true, Position: next, Forward: true}).(historyMessages)
		if page.Parts[0].Position != next || page.Later == 0 && page.Parts[len(page.Parts)-1].Position != 112 {
			t.Fatal("incorrect forward context")
		}
		next = page.Later
	}
	want := int64(11)
	for next := first.Newer; next != 0; {
		page := read(historyQuery{Action: "read", Request: next, Forward: true}).(conversationPage)
		for _, turn := range page.Turns {
			if turn.ID != want {
				t.Fatalf("request %d, want %d", turn.ID, want)
			}
			want++
		}
		next = page.Newer
	}
	if want != 29 {
		t.Fatal("missing final requests")
	}
	last := read(historyQuery{Action: "read", Request: 28}).(conversationPage)
	if last.Older != 20 || last.Newer != 0 || last.Turns[0].ID != 21 {
		t.Fatal("wrong final window")
	}
}
