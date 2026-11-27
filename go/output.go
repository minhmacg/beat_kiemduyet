package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

type outReaction struct {
	ActorID   string `json:"actorId"`
	ActorName string `json:"actorName,omitempty"`
	Reaction  string `json:"reaction"`
}

type outMessage struct {
	ID          string        `json:"id"`
	Timestamp   int64         `json:"timestamp"`
	Time        string        `json:"time"`
	SenderID    string        `json:"senderId,omitempty"`
	SenderName  string        `json:"senderName,omitempty"`
	Type        string        `json:"type"`
	Text        string        `json:"text,omitempty"`
	Edited      bool          `json:"edited,omitempty"`
	Forwarded   bool          `json:"forwarded,omitempty"`
	StickerID   string        `json:"stickerId,omitempty"`
	ReplyTo     *replyRec     `json:"replyTo,omitempty"`
	Mentions    []mentionRec  `json:"mentions,omitempty"`
	Attachments []attachment  `json:"attachments,omitempty"`
	Reactions   []outReaction `json:"reactions,omitempty"`
}

type outParticipant struct {
	ID       string `json:"id"`
	Name     string `json:"name,omitempty"`
	Nickname string `json:"nickname,omitempty"`
}

type outThread struct {
	ThreadID            string           `json:"threadId"`
	ThreadName          string           `json:"threadName"`
	ExportedAt          string           `json:"exportedAt"`
	Since               *string          `json:"since"`
	ReachedBeginning    bool             `json:"reachedBeginning"`
	StopReason          string           `json:"stopReason"`
	HistoryLoadedBackTo *string          `json:"historyLoadedBackTo"`
	MessageCount        int              `json:"messageCount"`
	Participants        []outParticipant `json:"participants"`
	Messages            []outMessage     `json:"messages"`
}

func fmtTime(ms int64) string { return time.UnixMilli(ms).Format("2006-01-02 15:04:05") }
func fmtDay(ms int64) string  { return time.UnixMilli(ms).Format("2006-01-02") }
func idStr(id int64) string {
	if id == 0 {
		return ""
	}
	return strconv.FormatInt(id, 10)
}

// buildOutput must be called with e.mu held.
func (e *exporter) buildOutput(j *job, cutoff int64) *outThread {
	recs := make([]*msgRec, 0, len(j.msgs))
	for _, m := range j.msgs {
		if m.Timestamp > 0 && m.Timestamp >= cutoff {
			recs = append(recs, m)
		}
	}
	sort.Slice(recs, func(a, b int) bool {
		if recs[a].Timestamp != recs[b].Timestamp {
			return recs[a].Timestamp < recs[b].Timestamp
		}
		return recs[a].ID < recs[b].ID
	})
	participants := map[int64]bool{}
	for id := range j.participants {
		participants[id] = true
	}
	msgs := make([]outMessage, 0, len(recs))
	for _, m := range recs {
		typ := "message"
		if m.IsSystem {
			typ = "system"
		} else if m.Unsent {
			typ = "unsent"
		}
		om := outMessage{ID: m.ID, Timestamp: m.Timestamp, Time: fmtTime(m.Timestamp), SenderID: idStr(m.SenderID),
			SenderName: e.contacts[m.SenderID], Type: typ, Text: m.Text, Edited: m.Edited, Forwarded: m.Forwarded,
			StickerID: idStr(m.StickerID), Attachments: j.attachments[m.ID]}
		if m.SenderID != 0 {
			participants[m.SenderID] = true
		}
		if m.ReplyTo != nil {
			r := *m.ReplyTo
			if id, err := strconv.ParseInt(r.SenderID, 10, 64); err == nil {
				r.Sender = e.contacts[id]
			}
			om.ReplyTo = &r
		}
		for _, mn := range m.Mentions {
			if id, err := strconv.ParseInt(mn.UserID, 10, 64); err == nil {
				mn.Name = e.contacts[id]
			}
			om.Mentions = append(om.Mentions, mn)
		}
		if rs := j.reactions[m.ID]; len(rs) > 0 {
			actors := make([]int64, 0, len(rs))
			for a := range rs {
				actors = append(actors, a)
			}
			sort.Slice(actors, func(a, b int) bool { return actors[a] < actors[b] })
			for _, a := range actors {
				om.Reactions = append(om.Reactions, outReaction{ActorID: idStr(a), ActorName: e.contacts[a], Reaction: rs[a]})
			}
		}
		msgs = append(msgs, om)
	}
	var plist []outParticipant
	for id := range participants {
		plist = append(plist, outParticipant{ID: idStr(id), Name: e.contacts[id], Nickname: j.participants[id]})
	}
	sort.Slice(plist, func(a, b int) bool { return plist[a].ID < plist[b].ID })

	out := &outThread{
		ThreadID: strconv.FormatInt(j.tk, 10), ThreadName: e.threadNames[j.tk], ExportedAt: time.Now().UTC().Format(time.RFC3339),
		ReachedBeginning: j.state == "done-beginning" || j.state == "done-no-older-data", StopReason: j.state,
		MessageCount: len(msgs), Participants: plist, Messages: msgs,
	}
	if cutoff > 0 {
		s := fmtTime(cutoff)
		out.Since = &s
	}
	if ts, _ := j.historyStart(); ts > 0 {
		s := fmtTime(ts)
		out.HistoryLoadedBackTo = &s
	}
	return out
}

var unsafeChars = regexp.MustCompile(`[\\/:*?"<>|\s]+`)

// fileName: messenger_<group>_<oldest day>_<newest day>_<group id>.json
func fileName(o *outThread) string {
	name := strings.Trim(unsafeChars.ReplaceAllString(o.ThreadName, "_"), "_")
	if r := []rune(name); len(r) > 60 {
		name = string(r[:60])
	}
	if name == "" {
		name = "thread"
	}
	rng := "empty"
	if n := len(o.Messages); n > 0 {
		rng = fmtDay(o.Messages[0].Timestamp) + "_" + fmtDay(o.Messages[n-1].Timestamp)
	}
	return fmt.Sprintf("messenger_%s_%s_%s.json", name, rng, o.ThreadID)
}

func writeOutput(dir string, o *outThread) (string, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	path := filepath.Join(dir, fileName(o))
	data, err := json.MarshalIndent(o, "", " ")
	if err != nil {
		return "", err
	}
	tmp := path + ".part"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return "", err
	}
	return path, os.Rename(tmp, path)
}
