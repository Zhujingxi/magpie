package gateway

import (
	"cmp"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strconv"

	"github.com/yetone/magpie/internal/redact"
	"github.com/yetone/magpie/internal/sessions"
	_ "github.com/yetone/magpie/internal/sqlitedb"
	"github.com/yetone/magpie/internal/usage"
)

// Each repeated context part costs a pair of integer ids and its position.
// The last reference going away releases the message in the same transaction.
const trafficSchema = `
CREATE TABLE IF NOT EXISTS requests (
 id INTEGER PRIMARY KEY AUTOINCREMENT,
 started TEXT NOT NULL, caller TEXT NOT NULL, agent TEXT, session TEXT, native_session TEXT,
 subagent TEXT, parent_agent TEXT, kind TEXT, endpoint TEXT, model TEXT, provider TEXT,
 response_id TEXT, status INTEGER, http_status INTEGER, partial INTEGER NOT NULL,
 input_tokens INTEGER, output_tokens INTEGER, cache_read INTEGER, cache_write INTEGER,
 reasoning_tokens INTEGER, total_tokens INTEGER GENERATED ALWAYS AS (input_tokens + output_tokens) VIRTUAL
);
CREATE INDEX IF NOT EXISTS by_session ON requests(session,started,id);
CREATE INDEX IF NOT EXISTS by_time ON requests(started,id);
CREATE TABLE IF NOT EXISTS usage_rows (
 request_id INTEGER NOT NULL REFERENCES requests ON DELETE CASCADE,
 position INTEGER NOT NULL, route_id INTEGER, vendor_request_id TEXT, kind TEXT, model TEXT,
 requested TEXT, served TEXT, provider TEXT, status INTEGER, error TEXT, stop TEXT,
 duration_ms INTEGER, tries INTEGER, handed_on INTEGER, rejected INTEGER,
 uncached_input INTEGER, cache_read INTEGER, cache_write INTEGER, output_tokens INTEGER,
 reasoning_tokens INTEGER, PRIMARY KEY(request_id,position)
) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS messages (
 id INTEGER PRIMARY KEY, digest BLOB UNIQUE NOT NULL,
 role TEXT, kind TEXT, tool TEXT, tool_id TEXT, text TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS parts (
 request_id INTEGER NOT NULL REFERENCES requests ON DELETE CASCADE,
 position INTEGER NOT NULL, output INTEGER NOT NULL,
 message_id INTEGER NOT NULL REFERENCES messages,
 PRIMARY KEY(request_id,position)
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS by_message ON parts(message_id);
CREATE TRIGGER IF NOT EXISTS forget_unused AFTER DELETE ON parts BEGIN
 DELETE FROM messages WHERE id=OLD.message_id
 AND NOT EXISTS(SELECT 1 FROM parts WHERE message_id=OLD.message_id);
END;
CREATE VIEW IF NOT EXISTS transcript AS
 SELECT p.request_id, p.position, CASE WHEN p.output THEN 'output' ELSE 'input' END AS side,
 m.role, m.kind, m.tool, m.tool_id, m.text, p.message_id
 FROM parts p JOIN messages m ON m.id=p.message_id;
`

const trafficLimit = 64 << 30

func trafficSQLite(path string) (*sql.DB, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if err == nil {
		// Some NAS volumes inherit an execute bit from the directory.
		err = errors.Join(f.Chmod(0600), f.Close())
	}
	if err != nil && !errors.Is(err, os.ErrExist) {
		return nil, err
	}
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
		return nil, errors.New("traffic database must be a private regular file")
	}
	u := url.URL{Scheme: "file", Path: filepath.ToSlash(path)}
	// Use a rollback journal. Readers cannot pin an ever-growing WAL.
	pages := strconv.Itoa(trafficLimit / 4096)
	db, err := sql.Open("sqlite", u.String()+"?_pragma=busy_timeout(3000)&_pragma=foreign_keys(1)&_pragma=page_size(4096)&_pragma=max_page_count("+pages+")")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err = db.Exec("PRAGMA journal_mode=DELETE;" + trafficSchema); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

// Trim in small batches so a full database never needs a second copy or
// a blocking VACUUM. SQLite reuses the pages for subsequent requests.
func (store *trafficDB) makeRoom(limit int64) error {
	for {
		var used int64
		err := store.db.QueryRow(`SELECT (page_count-freelist_count)*page_size
   FROM pragma_page_count, pragma_freelist_count, pragma_page_size`).Scan(&used)
		if err != nil || used < limit {
			return err
		}
		result, err := store.db.Exec(`DELETE FROM requests WHERE id IN
   (SELECT id FROM requests ORDER BY started,id LIMIT 32)`)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil || n == 0 {
			return err
		}
	}
}

func (store *trafficDB) writeTurn(t trafficTurn) error {
	if err := trafficSpace(store.dir); err != nil {
		return err
	}
	if err := store.makeRoom(trafficLimit - (128 << 20)); err != nil {
		return err
	}
	parts := t.parts()
	tx, err := store.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	id, err := t.insertRequest(tx, parts.Cut)
	if err != nil {
		return err
	}
	for i, row := range t.rows {
		_, err = tx.Exec(`INSERT INTO usage_rows VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			id, i, row.RouteID, row.RequestID, row.Kind, row.Model, row.Requested, row.Served, row.Provider, row.Status,
			redact.Scrub(row.Error), row.Stop, row.Millis, row.Tries, row.HandedOn, row.Rejected,
			row.Input, row.CacheRead, row.CacheWrite, row.Output, row.Reasoning)
		if err != nil {
			return err
		}
	}
	if err := saveTrafficParts(tx, id, parts); err != nil {
		return err
	}
	return tx.Commit()
}

func (t trafficTurn) insertRequest(tx *sql.Tx, cut bool) (int64, error) {
	var final usage.Record
	if len(t.rows) > 0 {
		final = t.rows[len(t.rows)-1]
	}
	var uncached, output, read, write, reasoning int
	for _, row := range t.rows {
		// Include billed retries and advisor work once. Reasoning is a
		// subset of output. Cache hits and writes are separate from Input.
		uncached += row.Input
		output += row.Output
		read += row.CacheRead
		write += row.CacheWrite
		reasoning += row.Reasoning
		if !row.HandedOn && row.Kind != usage.KindAdvisor && row.Source != usage.SourceSearch {
			final = row
		}
	}
	res, err := tx.Exec(`INSERT INTO requests
  (started,caller,agent,session,native_session,subagent,parent_agent,kind,endpoint,model,provider,
   response_id,status,http_status,partial,input_tokens,output_tokens,cache_read,cache_write,reasoning_tokens)
  VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		t.at.UTC().Format("2006-01-02T15:04:05.000000000Z"), t.caller, cmp.Or(final.Agent, t.agent), cmp.Or(final.Session, t.session),
		final.NativeSession, final.Subagent, final.ParentAgent, final.Kind, t.endpoint,
		cmp.Or(final.Served, final.Model, t.model), final.Provider, final.ResponseID, cmp.Or(final.Status, t.status),
		t.status, t.partial || cut || len(t.rows) == 0, uncached+read+write, output, read, write, reasoning)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

func saveTrafficParts(tx *sql.Tx, id int64, parts sessions.GatewayTurn) error {
	lookup, err := tx.Prepare("SELECT id FROM messages WHERE digest=?")
	if err != nil {
		return err
	}
	defer lookup.Close()
	link, err := tx.Prepare("INSERT INTO parts VALUES(?,?,?,?)")
	if err != nil {
		return err
	}
	defer link.Close()
	pos := 0
	for side, list := range [][]sessions.Part{parts.Input, parts.Output} {
		for _, p := range list {
			if p.Kind == "thinking" || p.Text == "" {
				continue
			}
			// Scrub after assembling deltas too: a secret can span SSE frames.
			p.Text = redact.Scrub(p.Text)
			h := sha256.New()
			for _, field := range []string{p.Role, p.Kind, p.Name, p.ToolID, p.Text} {
				var size [8]byte
				binary.LittleEndian.PutUint64(size[:], uint64(len(field)))
				h.Write(size[:])
				h.Write([]byte(field))
			}
			digest := h.Sum(nil)
			var msg int64
			err := lookup.QueryRow(digest).Scan(&msg)
			if errors.Is(err, sql.ErrNoRows) {
				err = tx.QueryRow(`INSERT INTO messages(digest,role,kind,tool,tool_id,text)
     VALUES(?,?,?,?,?,?) RETURNING id`, digest, p.Role, p.Kind, p.Name, p.ToolID, p.Text).Scan(&msg)
			}
			if err != nil {
				return err
			}
			if _, err = link.Exec(id, pos, side, msg); err != nil {
				return err
			}
			pos++
		}
	}
	return nil
}
