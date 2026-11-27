package main

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.mau.fi/mautrix-meta/pkg/messagix"
	"go.mau.fi/mautrix-meta/pkg/messagix/socket"
	"go.mau.fi/mautrix-meta/pkg/messagix/table"
)

const (
	quietPeriod   = 800 * time.Millisecond // batch is complete after this much silence
	answeredGrace = 3 * time.Second        // server answered but sent no data for the thread
	batchTimeout  = 12 * time.Second
	maxStale      = 3 // consecutive requests that bring nothing older => done
)

type msgRec struct {
	ID        string
	Timestamp int64
	SenderID  int64
	Text      string
	IsSystem  bool
	Unsent    bool
	Forwarded bool
	Edited    bool
	StickerID int64
	ReplyTo   *replyRec
	Mentions  []mentionRec
}

type replyRec struct {
	MessageID string `json:"messageId"`
	Text      string `json:"text,omitempty"`
	SenderID  string `json:"senderId,omitempty"`
	Sender    string `json:"senderName,omitempty"`
}

type mentionRec struct {
	UserID string `json:"userId"`
	Name   string `json:"name,omitempty"`
	Offset int    `json:"offset"`
	Length int    `json:"length"`
}

type attachment map[string]any

type job struct {
	tk           int64
	msgs         map[string]*msgRec
	reactions    map[string]map[int64]string
	attachments  map[string][]attachment
	participants map[int64]string // contact id -> nickname

	activity     int
	lastActivity time.Time

	oldestTs    int64
	oldestID    string
	rangeMinTs  int64
	rangeMinID  string
	haveRange   bool
	rangeNoMore bool
	ranges      int
	batch       *batchState

	state    string
	requests int
	started  time.Time
}

type batchState struct {
	refTs int64
	list  [][2]any // [ts int64, id string]
}

type exporter struct {
	cli   *messagix.Client
	debug bool

	mu           sync.Mutex
	contacts     map[int64]string
	threadNames  map[int64]string
	threadTypes  map[int64]table.ThreadType
	threadOrder  []int64                   // order threads were first seen
	threadActive map[int64]int64           // last activity (ms)
	threadFolder map[int64]int64           // parent thread key: 0 inbox, -1 message requests, -28 filtered
	ranges       map[[2]int64]*threadRange // [sync group, parent thread key] -> loaded range
	rangeGen     int
	jobs         map[int64]*job

	connected     chan struct{}
	connectedOnce sync.Once
	fatal         chan error
}

func newExporter() *exporter {
	return &exporter{
		contacts:     map[int64]string{},
		threadNames:  map[int64]string{},
		threadTypes:  map[int64]table.ThreadType{},
		threadActive: map[int64]int64{},
		threadFolder: map[int64]int64{},
		ranges:       map[[2]int64]*threadRange{},
		jobs:         map[int64]*job{},
		connected:    make(chan struct{}),
		fatal:        make(chan error, 1),
	}
}

func (e *exporter) handleEvent(_ context.Context, evt any) {
	switch v := evt.(type) {
	case *table.LSTable:
		if e.debug {
			logf("push: %s", tableSummary(v))
			for _, r := range v.LSUpsertSyncGroupThreadsRange {
				logf("  range sg=%d ptk=%d min=%s more=%v", r.SyncGroup, r.ParentThreadKey, fmtTime(r.MinLastActivityTimestampMS), r.HasMoreBefore)
			}
			for _, r := range v.LSUpsertInboxThreadsRange {
				logf("  inboxrange sg=%d min=%s more=%v", r.SyncGroup, fmtTime(r.MinLastActivityTimestampMs), r.HasMoreBefore)
			}
			for _, r := range v.LSUpdateThreadsRangesV2 {
				logf("  rangeV2 folder=%s ptk=%d min=%s", r.FolderName, r.ParentThreadKey, fmtTime(r.MinLastActivityTimestampMs))
			}
			for _, th := range v.LSDeleteThenInsertThread {
				logf("  thread %s type=%d folder=%s ptk=%d", fmtTime(th.LastActivityTimestampMs), th.ThreadType, th.FolderName, th.ParentThreadKey)
			}
		}
		e.ingest(v)
	case *messagix.ConnectedEvent:
		e.connectedOnce.Do(func() { close(e.connected) })
	case *messagix.PermanentErrorEvent:
		select {
		case e.fatal <- v.Err:
		default:
		}
	}
}

func touch(j *job) { j.activity++; j.lastActivity = time.Now() }

func (e *exporter) ingest(t *table.LSTable) {
	if t == nil {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()

	for _, c := range t.LSVerifyContactRowExists {
		if c.Name != "" {
			e.contacts[c.ContactId] = c.Name
		}
	}
	for _, c := range t.LSDeleteThenInsertContact {
		if c.Name != "" {
			e.contacts[c.Id] = c.Name
		}
	}
	for _, th := range t.LSDeleteThenInsertThread {
		if _, seen := e.threadTypes[th.ThreadKey]; !seen {
			e.threadOrder = append(e.threadOrder, th.ThreadKey)
		}
		e.threadTypes[th.ThreadKey] = th.ThreadType
		e.threadFolder[th.ThreadKey] = th.ParentThreadKey
		if th.LastActivityTimestampMs > e.threadActive[th.ThreadKey] {
			e.threadActive[th.ThreadKey] = th.LastActivityTimestampMs
		}
		if th.ThreadName != "" {
			e.threadNames[th.ThreadKey] = th.ThreadName
		}
	}
	for _, r := range t.LSUpsertSyncGroupThreadsRange {
		e.ranges[[2]int64{r.SyncGroup, r.ParentThreadKey}] = &threadRange{MinTs: r.MinLastActivityTimestampMS, MinTk: r.MinThreadKey, More: r.HasMoreBefore}
		e.rangeGen++
	}
	for _, th := range t.LSSyncUpdateThreadName {
		if th.ThreadName != "" {
			e.threadNames[th.ThreadKey] = th.ThreadName
		}
	}
	for _, p := range t.LSAddParticipantIdToGroupThread {
		if j := e.jobs[p.ThreadKey]; j != nil {
			j.participants[p.ContactId] = p.Nickname
		}
	}

	for _, m := range t.LSUpsertMessage {
		e.addMessage(m.ToInsert())
	}
	for _, m := range t.LSInsertMessage {
		e.addMessage(m)
	}
	for _, m := range t.LSDeleteThenInsertMessage {
		e.addMessage(&table.LSInsertMessage{
			Text: m.Text, ThreadKey: m.ThreadKey, TimestampMs: m.TimestampMs, MessageId: m.MessageId,
			SenderId: m.SenderId, StickerId: m.StickerId, IsAdminMessage: m.IsAdminMessage, IsUnsent: m.IsUnsent,
			MentionOffsets: m.MentionOffsets, MentionLengths: m.MentionLengths, MentionIds: m.MentionIds,
			ReplySourceId: m.ReplySourceId, ReplySnippet: m.ReplySnippet, ReplyMessageText: m.ReplyMessageText,
			ReplyToUserId: m.ReplyToUserId, IsForwarded: m.IsForwarded,
		})
	}
	for _, ed := range t.LSEditMessage {
		for _, j := range e.jobs {
			if m := j.msgs[ed.MessageID]; m != nil {
				m.Text = ed.Text
				m.Edited = true
				touch(j)
			}
		}
	}
	for _, r := range t.LSUpsertReaction {
		if j := e.jobs[r.ThreadKey]; j != nil && r.MessageId != "" {
			if j.reactions[r.MessageId] == nil {
				j.reactions[r.MessageId] = map[int64]string{}
			}
			j.reactions[r.MessageId][r.ActorId] = r.Reaction
			touch(j)
		}
	}
	for _, r := range t.LSDeleteReaction {
		if j := e.jobs[r.ThreadKey]; j != nil {
			delete(j.reactions[r.MessageId], r.ActorId)
			touch(j)
		}
	}

	for _, a := range t.LSInsertBlobAttachment {
		e.addAttachment(a.ThreadKey, a.MessageId, attachment{"kind": "file", "type": int64(a.AttachmentType), "fbid": a.AttachmentFbid,
			"filename": a.Filename, "mimeType": a.PlayableUrlMimeType, "url": a.PlayableUrl, "preview": a.PreviewUrl})
	}
	for _, a := range t.LSInsertAttachment {
		e.addAttachment(a.ThreadKey, a.MessageId, attachment{"kind": "file", "type": int64(a.AttachmentType), "fbid": a.AttachmentFbid,
			"filename": a.Filename, "mimeType": a.PlayableUrlMimeType, "url": a.PlayableUrl, "preview": a.PreviewUrl,
			"description": a.AccessibilitySummaryText})
	}
	for _, a := range t.LSInsertXmaAttachment {
		e.addAttachment(a.ThreadKey, a.MessageId, attachment{"kind": "share", "type": int64(a.AttachmentType), "fbid": a.AttachmentFbid,
			"title": a.TitleText, "subtitle": a.SubtitleText, "description": a.DescriptionText, "link": a.ActionUrl,
			"url": a.PlayableUrl, "preview": a.PreviewUrl})
	}
	for _, a := range t.LSInsertStickerAttachment {
		url := a.PlayableUrl
		if url == "" {
			url = a.ImageUrl
		}
		e.addAttachment(a.ThreadKey, a.MessageId, attachment{"kind": "sticker", "fbid": a.AttachmentFbid,
			"label": a.AccessibilitySummaryText, "url": url, "preview": a.PreviewUrl})
	}
	for _, a := range t.LSInsertAttachmentItem {
		url := a.PlayableUrl
		if url == "" {
			url = a.ImageUrl
		}
		e.addAttachment(a.ThreadKey, a.MessageId, attachment{"kind": "item", "fbid": a.AttachmentFbid,
			"title": a.TitleText, "subtitle": a.SubtitleText, "url": url, "preview": a.PreviewUrl})
	}

	for _, r := range t.LSInsertNewMessageRange {
		j := e.jobs[r.ThreadKey]
		if j == nil {
			continue
		}
		// Messenger's own record of how far back the loaded history reaches. Unlike the oldest
		// message seen, it can't be dragged back by a stray pinned / replied-to message.
		if r.MinMessageId != "" && r.MinTimestampMs > 0 && (!j.haveRange || r.MinTimestampMs < j.rangeMinTs) {
			j.rangeMinTs, j.rangeMinID, j.haveRange = r.MinTimestampMs, r.MinMessageId, true
			j.rangeNoMore = !r.HasMoreBefore
		}
		j.ranges++
		touch(j)
	}
	for _, r := range t.LSUpdateExistingMessageRange {
		if j := e.jobs[r.ThreadKey]; j != nil {
			touch(j)
		}
	}
}

// addMessage must be called with e.mu held.
func (e *exporter) addMessage(m *table.LSInsertMessage) {
	j := e.jobs[m.ThreadKey]
	if j == nil || m.MessageId == "" {
		return
	}
	rec := j.msgs[m.MessageId]
	if rec == nil {
		rec = &msgRec{ID: m.MessageId}
		j.msgs[m.MessageId] = rec
	}
	rec.Timestamp = m.TimestampMs
	rec.SenderID = m.SenderId
	rec.Text = m.Text
	rec.IsSystem = m.IsAdminMessage
	rec.Unsent = m.IsUnsent
	rec.Forwarded = m.IsForwarded
	rec.StickerID = m.StickerId
	if m.MentionIds != "" {
		ids := strings.Split(m.MentionIds, ",")
		offs := strings.Split(m.MentionOffsets, ",")
		lens := strings.Split(m.MentionLengths, ",")
		rec.Mentions = rec.Mentions[:0]
		for i, id := range ids {
			mr := mentionRec{UserID: strings.TrimSpace(id)}
			if i < len(offs) {
				mr.Offset, _ = strconv.Atoi(strings.TrimSpace(offs[i]))
			}
			if i < len(lens) {
				mr.Length, _ = strconv.Atoi(strings.TrimSpace(lens[i]))
			}
			rec.Mentions = append(rec.Mentions, mr)
		}
	}
	if m.ReplySourceId != "" {
		text := m.ReplyMessageText
		if text == "" {
			text = m.ReplySnippet
		}
		rec.ReplyTo = &replyRec{MessageID: m.ReplySourceId, Text: text}
		if m.ReplyToUserId != 0 {
			rec.ReplyTo.SenderID = strconv.FormatInt(m.ReplyToUserId, 10)
		}
	}
	if m.TimestampMs > 0 && (j.oldestTs == 0 || m.TimestampMs < j.oldestTs) {
		j.oldestTs, j.oldestID = m.TimestampMs, m.MessageId
	}
	if b := j.batch; b != nil && m.TimestampMs > 0 && m.TimestampMs < b.refTs {
		b.list = append(b.list, [2]any{m.TimestampMs, m.MessageId})
	}
	touch(j)
}

// addAttachment must be called with e.mu held.
func (e *exporter) addAttachment(tk int64, msgID string, a attachment) {
	j := e.jobs[tk]
	if j == nil || msgID == "" {
		return
	}
	for k, v := range a {
		if v == nil || v == "" || v == int64(0) {
			delete(a, k)
		}
	}
	key := fmt.Sprint(a["fbid"], a["url"], a["preview"], a["title"])
	for _, ex := range j.attachments[msgID] {
		if fmt.Sprint(ex["fbid"], ex["url"], ex["preview"], ex["title"]) == key {
			return
		}
	}
	j.attachments[msgID] = append(j.attachments[msgID], a)
	touch(j)
}

func (j *job) historyStart() (int64, string) {
	if j.haveRange {
		return j.rangeMinTs, j.rangeMinID
	}
	return j.oldestTs, j.oldestID
}

// contiguousStart: fallback when a batch has no range info. Walk newest -> oldest and stop at the
// first unusually large time gap, so one stray old message can't drag the history start back.
// Cutting too early only costs an extra request, never skips messages.
func contiguousStart(list [][2]any) (int64, string, bool) {
	if len(list) == 0 {
		return 0, "", false
	}
	seen := map[string]bool{}
	var desc [][2]any
	for _, x := range list {
		if id := x[1].(string); !seen[id] {
			seen[id] = true
			desc = append(desc, x)
		}
	}
	sort.Slice(desc, func(a, b int) bool { return desc[a][0].(int64) > desc[b][0].(int64) })
	last := desc[len(desc)-1]
	if len(desc) < 3 {
		return last[0].(int64), last[1].(string), true
	}
	gaps := make([]int64, len(desc)-1)
	for i := 1; i < len(desc); i++ {
		gaps[i-1] = desc[i-1][0].(int64) - desc[i][0].(int64)
	}
	sorted := append([]int64(nil), gaps...)
	sort.Slice(sorted, func(a, b int) bool { return sorted[a] < sorted[b] })
	limit := max(int64(86400000), 20*sorted[len(sorted)/2])
	for i, g := range gaps {
		if g > limit {
			return desc[i][0].(int64), desc[i][1].(string), true
		}
	}
	return last[0].(int64), last[1].(string), true
}

// applyBatchFallback must be called with e.mu held.
func (j *job) applyBatchFallback(rangesBefore int) {
	b := j.batch
	j.batch = nil
	if b == nil || j.ranges != rangesBefore {
		return // Messenger sent a range for this batch - trust it
	}
	if ts, id, ok := contiguousStart(b.list); ok && (!j.haveRange || ts < j.rangeMinTs) {
		j.rangeMinTs, j.rangeMinID, j.haveRange = ts, id, true
	}
}

// waitBatch returns once the thread received data and went quiet, or the server answered with no data.
func (e *exporter) waitBatch(ctx context.Context, j *job, since int, answeredAt time.Time) {
	start := time.Now()
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(100 * time.Millisecond):
		}
		e.mu.Lock()
		act, last := j.activity, j.lastActivity
		e.mu.Unlock()
		switch {
		case act > since && time.Since(last) >= quietPeriod:
			return
		case act == since && !answeredAt.IsZero() && time.Since(answeredAt) > answeredGrace:
			return
		case time.Since(start) > batchTimeout:
			return
		}
	}
}

func (e *exporter) request(ctx context.Context, j *job, task socket.Task) time.Time {
	e.mu.Lock()
	j.requests++
	e.mu.Unlock()
	reqCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	if _, err := e.cli.ExecuteTasks(reqCtx, task); err != nil {
		logf("  request for %d failed: %v", j.tk, err)
		return time.Time{}
	}
	return time.Now()
}

type exportOptions struct {
	Cutoff int64 // ms; 0 = full history
	Delay  time.Duration
	OutDir string
}

func (e *exporter) exportThread(ctx context.Context, tk int64, opt exportOptions) (*summary, error) {
	j := &job{tk: tk, msgs: map[string]*msgRec{}, reactions: map[string]map[int64]string{},
		attachments: map[string][]attachment{}, participants: map[int64]string{}, state: "starting", started: time.Now()}
	e.mu.Lock()
	e.jobs[tk] = j
	e.mu.Unlock()
	defer func() {
		e.mu.Lock()
		delete(e.jobs, tk)
		e.mu.Unlock()
	}()
	label := func() string {
		e.mu.Lock()
		defer e.mu.Unlock()
		if n := e.threadNames[tk]; n != "" {
			return n
		}
		return strconv.FormatInt(tk, 10)
	}

	// Latest messages first.
	e.mu.Lock()
	since := j.activity
	j.batch = &batchState{refTs: 1<<62 - 1}
	e.mu.Unlock()
	answered := e.request(ctx, j, &socket.CreateThreadTask{ThreadFBID: tk, SyncGroup: 1})
	e.waitBatch(ctx, j, since, answered)
	e.mu.Lock()
	empty := len(j.msgs) == 0
	since = j.activity
	e.mu.Unlock()
	if empty && ctx.Err() == nil {
		answered = e.request(ctx, j, &socket.FetchMessagesTask{ThreadKey: tk, ReferenceTimestampMs: time.Now().UnixMilli(), SyncGroup: 1, Cursor: e.cli.GetCursor(1)})
		e.waitBatch(ctx, j, since, answered)
	}
	e.mu.Lock()
	j.applyBatchFallback(0)
	empty = len(j.msgs) == 0
	j.state = "fetching"
	e.mu.Unlock()
	if empty {
		logf("[%s] no messages received - is this a non-encrypted chat you are in?", label())
	}

	stale := 0
	for !empty && ctx.Err() == nil {
		e.mu.Lock()
		refTs, refID := j.historyStart()
		if opt.Cutoff > 0 && refTs <= opt.Cutoff {
			j.state = "done-date"
		} else if j.rangeNoMore {
			j.state = "done-beginning"
		}
		if j.state != "fetching" {
			e.mu.Unlock()
			break
		}
		since = j.activity
		j.batch = &batchState{refTs: refTs}
		rangesBefore := j.ranges
		e.mu.Unlock()

		answered = e.request(ctx, j, &socket.FetchMessagesTask{ThreadKey: tk, ReferenceTimestampMs: refTs, ReferenceMessageId: refID, SyncGroup: 1, Cursor: e.cli.GetCursor(1)})
		e.waitBatch(ctx, j, since, answered)

		e.mu.Lock()
		j.applyBatchFallback(rangesBefore)
		newTs, _ := j.historyStart()
		count := len(j.msgs)
		e.mu.Unlock()
		if newTs >= refTs {
			stale++
			if stale >= maxStale {
				e.mu.Lock()
				j.state = "done-no-older-data"
				e.mu.Unlock()
				break
			}
		} else {
			stale = 0
			logf("[%s] %d messages, back to %s", label(), count, fmtTime(newTs))
		}
		select {
		case <-ctx.Done():
		case <-time.After(opt.Delay):
		}
	}
	if ctx.Err() != nil {
		j.state = "stopped"
	}

	e.mu.Lock()
	out := e.buildOutput(j, opt.Cutoff)
	e.mu.Unlock()
	path, err := writeOutput(opt.OutDir, out)
	s := &summary{ID: strconv.FormatInt(tk, 10), Name: out.ThreadName, Messages: out.MessageCount, StopReason: out.StopReason, File: path, Requests: j.requests}
	for _, m := range out.Messages {
		s.Reactions += len(m.Reactions)
	}
	if n := len(out.Messages); n > 0 {
		s.Oldest, s.Newest = out.Messages[0].Time, out.Messages[n-1].Time
	}
	if err != nil {
		return s, fmt.Errorf("writing file: %w", err)
	}
	logf("[%s] done (%s): %d messages, %d reactions, %d requests, %s -> %s",
		label(), j.state, s.Messages, s.Reactions, j.requests, time.Since(j.started).Round(time.Second), path)
	return s, nil
}

type summary struct {
	ID         string
	Name       string
	Messages   int
	Reactions  int
	Oldest     string
	Newest     string
	StopReason string
	File       string
	Requests   int
	Err        string
}
