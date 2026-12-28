package main

import (
	"regexp"
	"strings"
	"time"
)

// FACEIT names demos <match id>-<map number>-<part>.dem.zst, where the match ID
// is "1-" plus a UUID.
var faceitRe = regexp.MustCompile(`(?i)(\d+-[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})(?:-(\d{1,2})-(\d{1,2}))?`)

type matchRef struct {
	ID, Game, Part string
}

func parseFaceit(name string) matchRef {
	m := faceitRe.FindStringSubmatch(name)
	if m == nil {
		return matchRef{}
	}
	return matchRef{strings.ToLower(m[1]), m[2], m[3]}
}

// Short is the part of the ID used in file names: 8 characters of the UUID, plus
// the map number for map 2 and later of a series.
func (m matchRef) Short() string {
	if m.ID == "" {
		return ""
	}
	_, uuid, _ := strings.Cut(m.ID, "-")
	s := uuid[:8]
	if m.Game != "" && m.Game != "1" {
		s += "-m" + m.Game
	}
	return s
}

const (
	defaultTemplate = "{map}_{date}_{id}"
	dateFromFaceit  = "FACEIT match time"
	dateFromFile    = "download time"
)

// NameParts is everything a file name can be built from.
type NameParts struct {
	Map, ID, Team1, Team2 string
	When                  time.Time
	Confirmed             bool // When came from FACEIT, not from the file
	MarkUnconfirmed       bool
}

func shortMap(raw string) string {
	raw = strings.ReplaceAll(raw, `\`, "/")
	if i := strings.LastIndexByte(raw, '/'); i >= 0 {
		raw = raw[i+1:]
	}
	m := strings.ToLower(raw)
	for _, p := range []string{"de_", "cs_"} {
		if strings.HasPrefix(m, p) && len(m) > len(p) {
			m = m[len(p):]
			break
		}
	}
	if m = clean(m); m == "" {
		return "unknown-map"
	}
	return m
}

var (
	groupRe = regexp.MustCompile(`\[([^\[\]]*)\]`)
	tokenRe = regexp.MustCompile(`\{([a-z0-9]+)\}`)
	junkRe  = regexp.MustCompile(`[^A-Za-z0-9._-]+`)
	sepRe   = regexp.MustCompile(`_{2,}`)
	devRe   = regexp.MustCompile(`(?i)^(con|prn|aux|nul|com\d|lpt\d)(\.|$)`)
)

// clean keeps characters that are safe in Windows names and in the CS2 console,
// where a space would cut a playdemo command short.
func clean(s string) string {
	s = junkRe.ReplaceAllString(strings.TrimSpace(s), "_")
	return strings.Trim(sepRe.ReplaceAllString(s, "_"), "_.")
}

// BuildName fills in a template such as "{date}_{map}[_{team1}_vs_{team2}]_{id}".
// A part in square brackets is dropped when anything inside it is missing.
func BuildName(tpl string, p NameParts) string {
	if strings.TrimSpace(tpl) == "" {
		tpl = defaultTemplate
	}
	vals := map[string]string{"map": p.Map, "id": p.ID, "team1": clean(p.Team1), "team2": clean(p.Team2)}
	if !p.When.IsZero() {
		vals["date"] = p.When.Format("2006-01-02")
		if p.Confirmed {
			vals["time"] = p.When.Format("1504")
		} else if p.MarkUnconfirmed {
			vals["date"] += "dl"
		}
	}
	fill := func(s string) (string, bool) {
		full := true
		out := tokenRe.ReplaceAllStringFunc(s, func(t string) string {
			v := vals[t[1:len(t)-1]]
			full = full && v != ""
			return v
		})
		return out, full
	}
	s := groupRe.ReplaceAllStringFunc(tpl, func(g string) string {
		if out, ok := fill(g[1 : len(g)-1]); ok {
			return out
		}
		return ""
	})
	s, _ = fill(s)
	s = clean(s)
	if len(s) > 120 {
		s = strings.Trim(s[:120], "_.-")
	}
	if s == "" {
		s = "demo"
	}
	if devRe.MatchString(s) {
		s = "demo_" + s
	}
	return s
}
