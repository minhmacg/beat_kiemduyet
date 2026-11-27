// mxexport - export Messenger group chats (non end-to-end-encrypted) to JSON, without a browser.
//
// Uses the logged-in messenger.com session from Firefox automatically, and the open-source
// messagix library from mautrix-meta (AGPL-3.0) to talk to Messenger.
//
//	mxexport list
//	mxexport export --until 24/11/26 --out ./messenger-exports --parallel 3 <group id>...
//	mxexport export --until 24/11/26 --groups      # every group chat in the inbox list
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"

	"github.com/rs/zerolog"
	globalLog "github.com/rs/zerolog/log"

	"go.mau.fi/mautrix-meta/pkg/messagix"
	"go.mau.fi/mautrix-meta/pkg/messagix/httpclient"
)

func logf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, time.Now().Format("15:04:05")+" "+format+"\n", args...)
}

func usage() {
	fmt.Fprint(os.Stderr, `mxexport - export Messenger group chats to JSON using your Firefox login

Usage:
  mxexport list [--groups] [--active-since DATE] [--max N] [--profile DIR]
      List all your chats (most recently active first) with their ids and last activity.
      --groups          only group chats
      --active-since D  only chats active on/after this date (also makes listing faster)
      --max N           stop after N chats

  mxexport export [flags] <group id or messenger.com/t/... link>...
      --until DATE      oldest day to include: DD/MM/YY, DD/MM/YYYY or YYYY-MM-DD (default: full history)
      --out DIR         output folder (default: messenger-exports)
      --parallel N      chats exported at the same time (default 2, max 6)
      --delay DUR       pause between history requests per chat (default 400ms)
      --groups          export every group chat you're in (instead of / in addition to ids)
      --active-since D  with --groups: only groups with activity on/after this date
      --profile DIR     use this Firefox profile instead of auto-detecting
      --verbose         show library debug logs

Files: <out>/messenger_<group>_<oldest day>_<newest day>_<group id>.json
`)
}

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var err error
	switch os.Args[1] {
	case "list":
		err = runList(ctx, os.Args[2:])
	case "export":
		err = runExport(ctx, os.Args[2:])
	case "-h", "--help", "help":
		usage()
		return
	default:
		usage()
		os.Exit(2)
	}
	if err != nil {
		logf("error: %v", err)
		os.Exit(1)
	}
}

func connect(ctx context.Context, profile string, verbose bool) (*exporter, error) {
	ck, desc, err := firefoxCookies(profile)
	if err != nil {
		return nil, err
	}
	logf("Using %s", desc)

	level := zerolog.ErrorLevel
	if verbose {
		level = zerolog.DebugLevel
	}
	logger := zerolog.New(zerolog.ConsoleWriter{Out: os.Stderr, TimeFormat: "15:04:05"}).Level(level).With().Timestamp().Logger()
	globalLog.Logger = logger

	e := newExporter()
	e.debug = verbose
	e.cli = messagix.NewClient(ck, logger, &messagix.Config{})
	e.cli.SetEventHandler(e.handleEvent)

	user, initial, err := e.cli.LoadMessagesPage(ctx)
	if err != nil {
		if errors.Is(err, httpclient.ErrTokenInvalidated) {
			return nil, fmt.Errorf("Messenger rejected the Firefox session (%w) - open messenger.com in Firefox, make sure you're logged in, then retry", err)
		}
		return nil, fmt.Errorf("loading messenger: %w", err)
	}
	logf("Logged in as %s", user.GetName())
	e.ingest(initial)

	if err := e.cli.Connect(ctx); err != nil {
		return nil, fmt.Errorf("connecting: %w", err)
	}
	select {
	case <-e.connected:
	case err := <-e.fatal:
		return nil, fmt.Errorf("connection failed: %w", err)
	case <-time.After(60 * time.Second):
		return nil, fmt.Errorf("timed out connecting to Messenger")
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return e, nil
}

func runList(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("list", flag.ExitOnError)
	profile := fs.String("profile", "", "Firefox profile directory")
	verbose := fs.Bool("verbose", false, "debug logs")
	onlyGroups := fs.Bool("groups", false, "only group chats")
	maxN := fs.Int("max", 0, "stop after this many chats (0 = all)")
	activeSince := fs.String("active-since", "", "only chats active on/after this date")
	_ = fs.Parse(args)
	activeCutoff, err := parseUntil(*activeSince)
	if err != nil {
		return err
	}

	e, err := connect(ctx, *profile, *verbose)
	if err != nil {
		return err
	}
	defer e.cli.Disconnect()
	time.Sleep(2 * time.Second) // let the initial sync deliver names
	if err := e.loadAllThreads(ctx, *maxN, activeCutoff, *verbose); err != nil {
		logf("warning: stopped loading the chat list early: %v", err)
	}
	time.Sleep(time.Second)
	e.mu.Lock()
	defer e.mu.Unlock()
	fmt.Printf("%-20s  %-6s  %-10s  %s\n", "ID", "TYPE", "LAST", "NAME")
	shown := 0
	for _, tk := range e.sortedThreads() {
		kind := "group"
		if e.threadTypes[tk].IsOneToOne() {
			kind = "1:1"
		}
		if *onlyGroups && kind != "group" {
			continue
		}
		if activeCutoff > 0 && e.threadActive[tk] < activeCutoff {
			continue
		}
		if *maxN > 0 && shown >= *maxN {
			break
		}
		name := e.threadNames[tk]
		if name == "" && kind == "1:1" {
			name = e.contacts[tk]
		}
		last := ""
		if ts := e.threadActive[tk]; ts > 0 {
			last = fmtDay(ts)
		}
		fmt.Printf("%-20d  %-6s  %-10s  %s\n", tk, kind, last, name)
		shown++
	}
	logf("%d chats listed", shown)
	return nil
}

var digitsRe = regexp.MustCompile(`\d{5,}`)

func parseUntil(s string) (int64, error) {
	if s == "" {
		return 0, nil
	}
	for _, layout := range []string{"02/01/06", "2/1/06", "02/01/2006", "2/1/2006", "2006-01-02"} {
		if t, err := time.ParseInLocation(layout, s, time.Local); err == nil {
			return t.UnixMilli(), nil
		}
	}
	return 0, fmt.Errorf("unrecognized date %q (use DD/MM/YY, DD/MM/YYYY or YYYY-MM-DD)", s)
}

func runExport(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("export", flag.ExitOnError)
	until := fs.String("until", "", "oldest day to include")
	out := fs.String("out", "messenger-exports", "output folder")
	parallel := fs.Int("parallel", 2, "chats at the same time (max 6)")
	delay := fs.Duration("delay", 400*time.Millisecond, "pause between history requests")
	groups := fs.Bool("groups", false, "export every group chat you're in")
	activeSince := fs.String("active-since", "", "with --groups: only groups active on/after this date")
	profile := fs.String("profile", "", "Firefox profile directory")
	verbose := fs.Bool("verbose", false, "debug logs")
	_ = fs.Parse(args)

	cutoff, err := parseUntil(*until)
	if err != nil {
		return err
	}
	activeCutoff, err := parseUntil(*activeSince)
	if err != nil {
		return err
	}
	var ids []int64
	seen := map[int64]bool{}
	// Each argument may hold several ids/links separated by spaces, commas or newlines
	// (e.g. fish's `(cat file)` passes a whole line as one argument).
	for _, a := range fs.Args() {
		for _, tok := range strings.FieldsFunc(a, func(r rune) bool { return unicode.IsSpace(r) || r == ',' || r == ';' }) {
			m := digitsRe.FindString(tok)
			if m == "" {
				return fmt.Errorf("not a chat id or link: %q", tok)
			}
			id, _ := strconv.ParseInt(m, 10, 64)
			if !seen[id] {
				seen[id] = true
				ids = append(ids, id)
			}
		}
	}
	if len(ids) == 0 && !*groups {
		usage()
		return fmt.Errorf("give chat ids, or --groups")
	}
	if len(ids) > 0 {
		logf("%d chat id(s) given", len(ids))
	}

	e, err := connect(ctx, *profile, *verbose)
	if err != nil {
		return err
	}
	defer e.cli.Disconnect()
	if *groups {
		time.Sleep(2 * time.Second)
		if activeCutoff == 0 {
			logf("Loading your full chat list to find all groups (use --active-since to make this faster)")
		}
		if err := e.loadAllThreads(ctx, 0, activeCutoff, *verbose); err != nil {
			logf("warning: stopped loading the chat list early: %v", err)
		}
		time.Sleep(time.Second)
		e.mu.Lock()
		for _, tk := range e.sortedThreads() {
			if activeCutoff > 0 && e.threadActive[tk] < activeCutoff {
				continue
			}
			if e.threadFolder[tk] != 0 { // skip message requests / filtered
				continue
			}
			if !e.threadTypes[tk].IsOneToOne() && !seen[tk] {
				seen[tk] = true
				ids = append(ids, tk)
			}
		}
		e.mu.Unlock()
	}

	n := min(max(*parallel, 1), 6, len(ids))
	desc := "full history"
	if cutoff > 0 {
		desc = "back to " + fmtDay(cutoff)
	}
	logf("Exporting %d chat(s), %s, %d at a time, into %s", len(ids), desc, n, *out)
	opt := exportOptions{Cutoff: cutoff, Delay: *delay, OutDir: *out}

	start := time.Now()
	results := make([]*summary, len(ids))
	var next int
	var mu sync.Mutex
	var wg sync.WaitGroup
	for w := 0; w < n; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			time.Sleep(time.Duration(w) * 300 * time.Millisecond)
			for ctx.Err() == nil {
				mu.Lock()
				if next >= len(ids) {
					mu.Unlock()
					return
				}
				i := next
				next++
				mu.Unlock()
				s, err := e.exportThread(ctx, ids[i], opt)
				if s == nil {
					s = &summary{ID: strconv.FormatInt(ids[i], 10)}
				}
				if err != nil {
					s.Err = err.Error()
					logf("[%d] failed: %v", ids[i], err)
				}
				results[i] = s
			}
		}(w)
	}
	wg.Wait()

	logf("All done in %s.", time.Since(start).Round(time.Second))
	fmt.Printf("%-18s  %6s  %5s  %-16s  %-16s  %-18s  %s\n", "ID", "MSGS", "REACT", "OLDEST", "NEWEST", "STOP", "NAME")
	for _, s := range results {
		if s == nil {
			continue
		}
		stopReason := s.StopReason
		if s.Err != "" {
			stopReason = "ERROR: " + s.Err
		}
		fmt.Printf("%-18s  %6d  %5d  %-16s  %-16s  %-18s  %s\n", s.ID, s.Messages, s.Reactions, short(s.Oldest), short(s.Newest), stopReason, s.Name)
	}
	return ctx.Err()
}

func short(t string) string {
	if len(t) >= 16 {
		return t[:16]
	}
	return t
}
