package main

import (
	"database/sql"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	_ "modernc.org/sqlite"

	"go.mau.fi/mautrix-meta/pkg/messagix/cookies"
	"go.mau.fi/mautrix-meta/pkg/messagix/types"
)

// cookieSet is one logged-in Messenger/Facebook session found in a Firefox profile.
type cookieSet struct {
	Profile   string // profile directory
	Domain    string // "messenger.com" or "facebook.com"
	Container string // Firefox originAttributes ("" = default, otherwise e.g. container tab)
	Values    map[string]string
	LastUsed  int64 // lastAccessed of the xs cookie (microseconds)
}

func (c cookieSet) describe() string {
	where := filepath.Base(c.Profile)
	if c.Container != "" {
		where += " [" + c.Container + "]"
	}
	return fmt.Sprintf("%s cookies from Firefox profile %s", c.Domain, where)
}

func firefoxRoots() []string {
	home, _ := os.UserHomeDir()
	roots := []string{
		filepath.Join(home, ".config", "mozilla", "firefox"), // newer Linux installs (XDG)
		filepath.Join(home, ".mozilla", "firefox"),
		filepath.Join(home, ".var", "app", "org.mozilla.firefox", ".mozilla", "firefox"), // Flatpak
		filepath.Join(home, ".var", "app", "org.mozilla.firefox", "config", "mozilla", "firefox"),
		filepath.Join(home, "snap", "firefox", "common", ".mozilla", "firefox"),      // Snap
		filepath.Join(home, "Library", "Application Support", "Firefox", "Profiles"), // macOS
	}
	if appData := os.Getenv("APPDATA"); appData != "" {
		roots = append(roots, filepath.Join(appData, "Mozilla", "Firefox", "Profiles")) // Windows
	}
	return roots
}

func findProfiles(override string) ([]string, error) {
	if override != "" {
		if _, err := os.Stat(filepath.Join(override, "cookies.sqlite")); err != nil {
			return nil, fmt.Errorf("no cookies.sqlite in %s", override)
		}
		return []string{override}, nil
	}
	var out []string
	for _, root := range firefoxRoots() {
		matches, _ := filepath.Glob(filepath.Join(root, "*", "cookies.sqlite"))
		for _, m := range matches {
			out = append(out, filepath.Dir(m))
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no Firefox profiles found (looked in %s)", strings.Join(firefoxRoots(), ", "))
	}
	return out, nil
}

// readProfileCookies copies cookies.sqlite (+ WAL) to a temp dir, because Firefox keeps the
// original locked while running, then reads the Messenger/Facebook cookies from the copy.
func readProfileCookies(profile string) ([]cookieSet, error) {
	tmp, err := os.MkdirTemp("", "mxexport-cookies-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)
	for _, suffix := range []string{"", "-wal", "-shm"} {
		if err := copyFile(filepath.Join(profile, "cookies.sqlite"+suffix), filepath.Join(tmp, "cookies.sqlite"+suffix)); err != nil && suffix == "" {
			return nil, err
		}
	}
	db, err := sql.Open("sqlite", filepath.Join(tmp, "cookies.sqlite"))
	if err != nil {
		return nil, err
	}
	defer db.Close()
	rows, err := db.Query(`SELECT host, name, value, originAttributes, lastAccessed FROM moz_cookies
		WHERE host LIKE '%messenger.com' OR host LIKE '%facebook.com'`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	sets := map[string]*cookieSet{}
	for rows.Next() {
		var host, name, value, origin string
		var last int64
		if err := rows.Scan(&host, &name, &value, &origin, &last); err != nil {
			return nil, err
		}
		domain := "facebook.com"
		if strings.HasSuffix(host, "messenger.com") {
			domain = "messenger.com"
		}
		key := domain + "|" + origin
		s := sets[key]
		if s == nil {
			s = &cookieSet{Profile: profile, Domain: domain, Container: origin, Values: map[string]string{}}
			sets[key] = s
		}
		s.Values[name] = value
		if name == "xs" && last > s.LastUsed {
			s.LastUsed = last
		}
	}
	var out []cookieSet
	for _, s := range sets {
		out = append(out, *s)
	}
	return out, rows.Err()
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	defer out.Close()
	_, err = io.Copy(out, in)
	return err
}

// firefoxCookies picks the best logged-in session: messenger.com over facebook.com, then most recently used.
func firefoxCookies(profileOverride string) (*cookies.Cookies, string, error) {
	profiles, err := findProfiles(profileOverride)
	if err != nil {
		return nil, "", err
	}
	var candidates []cookieSet
	var readErrs []string
	for _, p := range profiles {
		sets, err := readProfileCookies(p)
		if err != nil {
			readErrs = append(readErrs, fmt.Sprintf("%s: %v", filepath.Base(p), err))
			continue
		}
		for _, s := range sets {
			if s.Values["xs"] != "" && s.Values["c_user"] != "" {
				candidates = append(candidates, s)
			}
		}
	}
	if len(candidates) == 0 {
		msg := "no logged-in messenger.com or facebook.com session found in Firefox - log in to messenger.com in Firefox first"
		if len(readErrs) > 0 {
			msg += " (errors: " + strings.Join(readErrs, "; ") + ")"
		}
		return nil, "", fmt.Errorf("%s", msg)
	}
	sort.Slice(candidates, func(i, j int) bool {
		a, b := candidates[i], candidates[j]
		if (a.Domain == "messenger.com") != (b.Domain == "messenger.com") {
			return a.Domain == "messenger.com"
		}
		return a.LastUsed > b.LastUsed
	})
	best := candidates[0]
	c := &cookies.Cookies{Platform: types.Messenger}
	if best.Domain == "facebook.com" {
		c.Platform = types.Facebook
	}
	vals := make(map[cookies.MetaCookieName]string, len(best.Values))
	for k, v := range best.Values {
		vals[cookies.MetaCookieName(k)] = v
	}
	c.UpdateValues(vals)
	desc := best.describe()
	if missing := c.GetMissingCookieNames(); len(missing) > 0 {
		desc += fmt.Sprintf(" (warning: missing %v)", missing)
	}
	return c, desc, nil
}
