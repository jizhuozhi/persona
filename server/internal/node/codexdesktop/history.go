package codexdesktop

import (
	"context"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/nwverse/persona/server/internal/nodeclient"
)

// HistoryReply tracks the last preview published for a watched Codex desktop chat.
type HistoryReply struct {
	stamp string
	text  string
}

// Poll reads a changed history revision. The WAL can change without the App's thread metadata moving.
// An empty first read clears text the hub may still hold from an earlier watch.
func (p *HistoryReply) Poll(ctx context.Context, db, thread string, read func(context.Context, string, string, any) error) (string, bool) {
	if db == "" {
		return "", false
	}
	stamp := db + ";" + thread + ";" + FileStamp(db) + FileStamp(db+"-wal")
	if stamp == p.stamp {
		return "", false
	}
	text, err := readCodexHistoryReply(ctx, db, thread, read)
	if err != nil {
		return "", false
	}
	changed := text != p.text || p.stamp == ""
	*p = HistoryReply{stamp: stamp, text: text}
	return text, changed
}

// readCodexHistoryReply reads at most one text block. Completed turns use the ordinary transcript
// projection. The newest turn must still be running, so an older interrupted turn cannot reappear.
func readCodexHistoryReply(ctx context.Context, db, thread string, read func(context.Context, string, string, any) error) (string, error) {
	if !nodeclient.ValidSessionID(thread) {
		return "", fmt.Errorf("invalid Codex history thread")
	}
	query := fmt.Sprintf(`
		WITH latest AS (
			SELECT turn_id, status FROM thread_turns WHERE thread_id = '%[1]s'
			ORDER BY rollout_ordinal DESC LIMIT 1
		)
		SELECT substr(json_extract(i.item_json, '$.text'), 1, 32768) AS text
		FROM latest t JOIN thread_items i ON i.thread_id = '%[1]s' AND i.turn_id = t.turn_id
		WHERE t.status = 'inProgress' AND i.item_type = 'agentMessage'
			AND COALESCE(json_extract(i.item_json, '$.delivery'), '') <> 'async'
			AND trim(COALESCE(json_extract(i.item_json, '$.text'), '')) <> ''
		ORDER BY i.rollout_ordinal DESC LIMIT 1`, thread)
	var rows []struct {
		Text string `json:"text"`
	}
	if err := read(ctx, db, query, &rows); err != nil {
		return "", err
	}
	if len(rows) == 0 {
		return "", nil
	}
	return rows[0].Text, nil
}

// DatabaseTarget is what sqlite3 -readonly is given to open the App's database at db. The App keeps its databases in WAL
// mode and removes their -wal and -shm when it closes one (it quit, or the database was idle); a read-only connection
// cannot open a WAL database whose -shm is gone ("unable to open database file", seen with macOS's sqlite3 3.51), so such
// a database is opened as immutable — without locks or a -shm — and read as it was last checkpointed: with the App's
// connection closed, the file holds every change it committed. The path otherwise (the App has it open, or it is not in
// WAL mode).
func DatabaseTarget(db string) string {
	if _, err := os.Stat(db + "-shm"); err == nil {
		return db
	}
	f, err := os.Open(db)
	if err != nil {
		return db
	}
	defer f.Close()
	var header [20]byte // bytes 18 and 19, the file format's write and read versions, are 2 in WAL mode
	if _, err := io.ReadFull(f, header[:]); err != nil || header[18] != 2 || header[19] != 2 {
		return db
	}
	p := filepath.ToSlash(db)
	if !strings.HasPrefix(p, "/") {
		p = "/" + p // C:/… on Windows: file:///C:/…
	}
	return (&url.URL{Scheme: "file", Path: p, RawQuery: "immutable=1"}).String()
}

// FileStamp identifies a database file revision by its timestamp and size.
func FileStamp(path string) string {
	st, err := os.Stat(path)
	if err != nil {
		return "-;"
	}
	return fmt.Sprintf("%d.%d;", st.ModTime().UnixNano(), st.Size())
}

// LatestDatabase finds the database with the largest numeric suffix.
func LatestDatabase(home, prefix string, glob func(string) ([]string, error)) string {
	paths, _ := glob(filepath.Join(home, prefix+"*.sqlite"))
	best, bestN := "", -1
	for _, p := range paths {
		n, err := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(filepath.Base(p), prefix), ".sqlite"))
		if err == nil && n > bestN {
			best, bestN = p, n
		}
	}
	return best
}

// PruneHistory removes the files of home's chats the App no longer lists, and temporary files a stopped write left
// behind.
func PruneHistory(dir, tag string, keep func(string) bool) {
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		name := e.Name()
		if strings.HasPrefix(name, ".write-") {
			if info, err := e.Info(); err == nil && time.Since(info.ModTime()) > time.Hour {
				os.Remove(filepath.Join(dir, name))
			}
			continue
		}
		if !strings.HasPrefix(name, tag+"-") {
			continue
		}
		thread := strings.TrimPrefix(name, tag+"-")
		for _, ext := range []string{".lock", ".mark", ".jsonl"} {
			thread = strings.TrimSuffix(thread, ext)
		}
		if !keep(thread) {
			os.Remove(filepath.Join(dir, name))
		}
	}
}
