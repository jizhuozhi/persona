package node

import (
	"context"
	"errors"
	"fmt"
)

// codexHistoryReply is kept only while a chat is watched. The WAL can change without the App's
// thread metadata moving, so both database files are part of the revision.
type codexHistoryReply struct {
	stamp string
	text  string
}

func (n *Node) pollCodexHistoryReply(w *watch) {
	if w.ctx.Err() != nil || n.codexHistoryHasLiveSource(w.id) {
		w.historyReply = codexHistoryReply{}
		return
	}
	src, thread, ok := n.codexAppHistoryChat(w.id)
	if !ok || thread.includeRunning || !n.codexAppHistoryWritable(src) {
		return
	}
	db := codexHistoryDBPath(src.home)
	if db == "" {
		return
	}
	// A continuation's active turn belongs to the leaf, never an earlier segment. Its filename
	// carries the physical database ID even though the watch uses the public conversation ID.
	leaf := src.thread
	if codexContinuationPath(thread.RolloutPath) {
		name, _ := stripCodexRolloutExt(thread.RolloutPath)
		leaf = name[len(name)-36:]
	}
	stamp := db + ";" + leaf + ";" + fileStamp(db) + fileStamp(db+"-wal")
	if stamp == w.historyReply.stamp {
		return
	}
	reply, err := readCodexHistoryReply(w.ctx, db, leaf)
	if err != nil {
		return
	}

	n.deltaMu.Lock()
	defer n.deltaMu.Unlock()
	// The app-server may have taken over while SQLite was reading. Give it the live-text channel.
	if w.ctx.Err() != nil || n.codexHistoryHasLiveSource(w.id) {
		w.historyReply = codexHistoryReply{}
		return
	}
	// The hub can retain an earlier watch's preview. An empty first read clears it.
	if reply != w.historyReply.text || w.historyReply.stamp == "" {
		n.notifyDelta(w.id, reply)
	}
	w.historyReply = codexHistoryReply{stamp: stamp, text: reply}
}

func (n *Node) codexHistoryHasLiveSource(id string) bool {
	_, thread, err := n.codexOwner(id)
	return thread.joined || err != nil && !errors.Is(err, errCodexNoOwner)
}

// readCodexHistoryReply reads at most one text block. Completed turns use the ordinary transcript
// projection. The newest turn must still be running, so an older interrupted turn cannot reappear.
func readCodexHistoryReply(ctx context.Context, db, thread string) (string, error) {
	if !validID(thread) {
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
	if err := querySQLite(ctx, db, query, &rows); err != nil {
		return "", err
	}
	if len(rows) == 0 {
		return "", nil
	}
	return rows[0].Text, nil
}
