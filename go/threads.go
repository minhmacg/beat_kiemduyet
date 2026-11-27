package main

import (
	"context"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"time"

	"go.mau.fi/mautrix-meta/pkg/messagix/socket"
	"go.mau.fi/mautrix-meta/pkg/messagix/table"
)

func (e *exporter) threadCount() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.threadOrder)
}

// tableSummary lists the non-empty tables in t (debugging aid).
func tableSummary(t *table.LSTable) string {
	if t == nil {
		return "nil"
	}
	v := reflect.ValueOf(t).Elem()
	var parts []string
	for i := 0; i < v.NumField(); i++ {
		if f := v.Field(i); f.Kind() == reflect.Slice && f.Len() > 0 {
			parts = append(parts, fmt.Sprintf("%s=%d", v.Type().Field(i).Name, f.Len()))
		}
	}
	return strings.Join(parts, " ")
}

type threadRange struct {
	MinTs, MinTk int64
	More         bool
}

func (e *exporter) rangeGeneration() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.rangeGen
}

// loadAllThreads pages through the chat list until every folder is fully loaded, or max chats are
// known (max <= 0 = no limit), or the lists reach chats last active before stopBefore (ms, 0 = no
// limit). The page load only includes the ~20 most recent chats.
//
// Messenger keeps one list per sync group (1 = regular, 95 = encrypted-capable) and folder
// (parent thread key 0 = inbox, -1 = message requests, -28 = filtered); each is paged from the
// oldest chat it has sent so far.
func (e *exporter) loadAllThreads(ctx context.Context, max int, stopBefore int64, debug bool) error {
	sent := map[[2]int64]threadRange{}
	repeats := map[[2]int64]int{}
	for page := 1; max <= 0 || e.threadCount() < max; page++ {
		type req struct {
			key [2]int64
			r   threadRange
		}
		var reqs []req
		e.mu.Lock()
		for key, r := range e.ranges {
			if !r.More || r.MinTs <= 0 || r.MinTs < stopBefore {
				continue
			}
			if prev, ok := sent[key]; ok && prev == *r {
				if repeats[key]++; repeats[key] >= 2 { // range stopped moving: treat as finished
					continue
				}
			} else {
				repeats[key] = 0
			}
			reqs = append(reqs, req{key, *r})
		}
		e.mu.Unlock()
		if len(reqs) == 0 {
			return nil
		}
		before, gen := e.threadCount(), e.rangeGeneration()
		for _, q := range reqs {
			sg, ptk := q.key[0], q.key[1]
			sent[q.key] = q.r
			task := &socket.FetchThreadsTask{
				ParentThreadKey: ptk, ReferenceThreadKey: q.r.MinTk, ReferenceActivityTimestamp: q.r.MinTs, SyncGroup: int(sg),
			}
			if sg == 1 {
				task.Cursor = e.cli.GetCursor(1)
			}
			if debug {
				logf("chat list request sg=%d folder=%d before %s", sg, ptk, fmtTime(q.r.MinTs))
			}
			rctx, cancel := context.WithTimeout(ctx, 20*time.Second)
			tbl, err := e.cli.ExecuteTasks(rctx, task)
			cancel()
			if err != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				logf("warning: chat list request failed: %v", err)
				continue
			}
			e.ingest(tbl)
		}
		// results arrive as sync pushes, each ending with an updated range
		for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline) && ctx.Err() == nil; {
			if e.rangeGeneration()-gen >= len(reqs) {
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
		time.Sleep(150 * time.Millisecond)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if n := e.threadCount(); n > before {
			logf("Loading chat list: %d chats", n)
		}
	}
	return nil
}

// sortedThreads returns thread keys, most recently active first. Call with e.mu held.
func (e *exporter) sortedThreads() []int64 {
	out := append([]int64(nil), e.threadOrder...)
	sort.SliceStable(out, func(a, b int) bool { return e.threadActive[out[a]] > e.threadActive[out[b]] })
	return out
}
