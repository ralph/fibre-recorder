// Package episode recognises which episode of a show a guide's programme is.
// Many guides have no field for it, only text: a number in the title, a
// subtitle, or nothing but the description (decision 57).
package episode

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"html"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
)

// Version goes up when Read or Judge say something else about a programme than
// before: what was kept of it can't be compared with that any more.
const Version = 1

// Programme is what a guide says about a programme.
type Programme struct {
	Title, Subtitle, Description string
	Episode                      string // the guide's own field, if it has one
}

// ID is what tells an episode apart from others of its show. Empty parts are
// unknown.
type ID struct {
	// Number is "S1E5", "#5" (no season), "3.1." (a date), or "?" and the
	// guide's own text.
	Number string `json:"number,omitempty"`
	// Also are other numbers, with "|" between them, if the guide has several:
	// it may leave out any of them later.
	Also string `json:"also,omitempty"`
	Part string `json:"part,omitempty"` // "1" of several that can share a number
	Name string `json:"name,omitempty"` // the episode's title, folded
	Text string `json:"text,omitempty"` // a hash of the folded description
}

// Reading is a programme's show and episode.
type Reading struct {
	Show   string // the title, folded, without numbers and marks; as it is if nothing is left
	Repeat bool   // the title says that it's a repeat
	ID     ID
}

// Verdict is how two programmes of the same show compare.
type Verdict int

const (
	Unclear Verdict = iota
	Unlike          // a name or a description differs, which may be a correction
	Same
	Other
)

var (
	repeatMark = regexp.MustCompile(`(?i)\s*[(\[]\s*(?:wh|wdh|w|wiederholung|repeat|rpt)\.?\s*[)\]]\s*$`)
	liveMark   = regexp.MustCompile(`(?i)^(?:live|neu|new)\s*:\s*|\s*[(\[](?:live|neu|new)[)\]]\s*$`)
	seasonEp   = regexp.MustCompile(`(?i)\(?\bS(\d{1,4})\s*[/.]?\s*E(\d{1,5})\b\)?`)
	epSeason   = regexp.MustCompile(`(?i)\(?\bE(\d{1,5})\s*[/.]?\s*S(\d{1,4})\b\)?`)
	seasonWord = regexp.MustCompile(`(?i)\(?\b(?:staffel|season)\s*(\d{1,4})\s*[-–,.:/]?\s*(?:folge|episode)\s*(\d{1,5})\b\)?`)
	wordSeason = regexp.MustCompile(`(?i)\(?\b(?:folge|episode)\s*(\d{1,5})\s*[-–,.:/]?\s*\(?(?:staffel|season)\s*(\d{1,4})\b\)?`)
	partOf     = regexp.MustCompile(`\s*\((\d{1,3})\s*/\s*\d{1,3}\)\s*$`)
	partWord   = regexp.MustCompile(`(?i)\s*[-:–,]?\s*\(?\b(?:teil|part)\s*(\d{1,3})(?:\s*/\s*\d{1,3})?\)?\s*$`)
	bracketed  = regexp.MustCompile(`\s*\((\d{1,5})\)\s*$`)
	worded     = regexp.MustCompile(`(?i)\s*[-:–,]?\s*\b(?:folge|episode)\s*(\d{1,5})\s*$`)
	dated      = regexp.MustCompile(`(?i)\s*(?:\b(?:vom|am)\b|-)?\s*\b(\d{1,2})\.(\d{1,2})\.(?:\d{4}|\d{2})?\s*$`)

	lone      = regexp.MustCompile(`(?i)^(?:E|\((?:E\s*)?)?(\d{1,5})\)?$`)
	wordFirst = regexp.MustCompile(`(?i)^(?:folge|episode)\s*(\d{1,5})(?:\s*[-:–.]\s*(.*))?$`)
	partFirst = regexp.MustCompile(`(?i)^(?:teil|part)\s*(\d{1,3})(?:\s*/\s*\d{1,3})?(?:\s*[-:–.]\s*(.*))?$`)
	// meta is a subtitle's year, age rating or country; year is when something
	// was made, not an episode; junk is a picture's file name.
	meta = regexp.MustCompile(`^(?:\d{4}|\d{1,2}\+?|[A-Z]{1,3}(?:, ?[A-Z]{1,3})*)$`)
	year = regexp.MustCompile(`^\(?(?:19|20)\d\d\)?$`)
	junk = regexp.MustCompile(`(?i)\blogo\b|\.(?:jpe?g|png|webp)\b|_`)
)

// Read recognises a programme.
func Read(p Programme) Reading {
	var r Reading
	title, number, part, repeat := readTitle(unescape(p.Title))
	r.Repeat = repeat
	r.Show = cmp.Or(fold(title), p.Title)
	subNumber, subPart, name := readSubtitle(unescape(p.Subtitle), r.Show)
	field, fieldPart := readField(unescape(p.Episode))
	best, also := pick(field, number, subNumber)
	r.ID = ID{Number: best, Also: also, Part: cmp.Or(fieldPart, part, subPart), Name: name, Text: hash(fold(unescape(p.Description)))}
	return r
}

// pick takes the number that says the most, of equal ones the first, and the
// others.
func pick(numbers ...string) (best, also string) {
	numbers = slices.DeleteFunc(numbers, func(n string) bool { return n == "" })
	if len(numbers) == 0 {
		return "", ""
	}
	slices.SortStableFunc(numbers, func(a, b string) int { return rank(b) - rank(a) })
	return numbers[0], strings.Join(slices.Compact(numbers)[1:], "|")
}

// rank is how much a number says about the episode. 0: there is none.
func rank(number string) int {
	switch {
	case number == "":
		return 0
	case number[0] == 'S':
		return 4
	case number[0] == '#':
		return 3
	case number[0] == '?':
		return 1
	}
	return 2 // a date
}

func seasoned(number string) bool { return rank(number) == 4 }

// Seasoned says whether the number has a season, so that it always means the
// same episode.
func (id ID) Seasoned() bool { return seasoned(id.Number) }

// number compares the numbers of the kind that says the most and that both
// have: "E5" of a season and "#105" of the whole show can be the same episode.
// It returns one that both have. ok is false if they have none in common.
func number(a, b ID) (common string, ok bool) {
	xs, ys := strings.Split(a.Number+"|"+a.Also, "|"), strings.Split(b.Number+"|"+b.Also, "|")
	best := 0
	for _, x := range xs {
		for _, y := range ys {
			switch r := rank(x); {
			case r == 0 || r != rank(y) || r < best:
			case x == y:
				common, best = x, r
			case r > best:
				common, best = "", r
			}
		}
	}
	return common, best == 0 || common != ""
}

// Compare says whether two programmes of one show are the same episode.
// Other is only for numbers that differ: names and descriptions get
// corrected. One of them must have only the texts that name an episode
// (Judge), or all programmes with one text for the show are the same.
func Compare(a, b ID) Verdict {
	n, ok := number(a, b)
	if !ok || a.Part != "" && b.Part != "" && a.Part != b.Part {
		return Other
	}
	if a.Name != "" && b.Name != "" {
		if a.Name == b.Name {
			return Same
		}
		return Unlike // also with equal numbers: parts of one episode
	}
	// A guide's own text may be one for the whole season.
	if n != "" && n[0] != '?' || a.Part != "" && a.Part == b.Part || a.Text != "" && a.Text == b.Text {
		return Same
	}
	if a.Text != "" && b.Text != "" {
		return Unlike
	}
	return Unclear
}

// readField reads the guide's own field, which can be as free as a title.
func readField(s string) (number, part string) {
	if s = strings.TrimSpace(s); s == "" {
		return "", ""
	}
	// The title's rules need something in front of a number.
	rest, number, part, _ := readTitle("x " + s)
	rest = strings.TrimSpace(strings.TrimPrefix(rest, "x"))
	if number != "" || rest == "" {
		return number, part
	}
	if m := lone.FindStringSubmatch(rest); m != nil {
		return "#" + trim(m[1]), part
	}
	return "?" + fold(rest), part
}

// cutSeason finds "S1E5", "E5S1" or the same in words, and returns what is
// around it.
func cutSeason(s string) (number, rest string) {
	for _, f := range []struct {
		re         *regexp.Regexp
		season, ep int
	}{{seasonEp, 1, 2}, {epSeason, 2, 1}, {seasonWord, 1, 2}, {wordSeason, 2, 1}} {
		if m := f.re.FindStringSubmatchIndex(s); m != nil {
			group := func(i int) string { return trim(s[m[2*i]:m[2*i+1]]) }
			return "S" + group(f.season) + "E" + group(f.ep), strings.Trim(s[:m[0]]+" "+s[m[1]:], " -–:")
		}
	}
	return "", s
}

// readTitle takes marks and numbers off a title, whatever their order.
func readTitle(t string) (show, number, part string, repeat bool) {
	t = strings.TrimSpace(t)
	set := func(n string) {
		if number == "" {
			number = n
		}
	}
	// cut takes off a match at the end, unless nothing would be left.
	cut := func(re *regexp.Regexp) []string {
		m := re.FindStringSubmatch(t)
		if m == nil || m[0] == t {
			return nil
		}
		t = strings.TrimSuffix(t, m[0])
		return m
	}
	for range 4 {
		before := t
		if cut(repeatMark) != nil {
			repeat = true
		}
		if s := strings.TrimSpace(liveMark.ReplaceAllString(t, "")); s != "" {
			t = s
		}
		if n, rest := cutSeason(t); n != "" && rest != "" {
			set(n)
			t = rest
		}
		if m := cut(partOf); m != nil {
			part = trim(m[1])
		}
		if m := cut(partWord); m != nil {
			part = trim(m[1])
		}
		if m := cut(bracketed); m != nil && !year.MatchString(m[1]) {
			set("#" + trim(m[1]))
		}
		if m := cut(worded); m != nil {
			set("#" + trim(m[1]))
		}
		if m := cut(dated); m != nil {
			set(trim(m[1]) + "." + trim(m[2]) + ".")
		}
		if t = strings.TrimSpace(t); t == before {
			break
		}
	}
	return t, number, part, repeat
}

// readSubtitle finds the number and the episode's title. Some guides put
// several things into the subtitle, with "║" between them.
func readSubtitle(s, show string) (number, part, name string) {
	parts := strings.Split(s, "║")
	for i, p := range parts {
		if p = strings.TrimSpace(p); p == "" {
			continue
		}
		if n, rest := cutSeason(p); n != "" && number == "" {
			number, p = n, rest
		} else if meta.MatchString(p) || year.MatchString(p) {
			continue
		} else if m := lone.FindStringSubmatch(p); m != nil && number == "" {
			number, p = "#"+trim(m[1]), ""
		} else if m := wordFirst.FindStringSubmatch(p); m != nil && number == "" {
			number, p = "#"+trim(m[1]), m[2]
		}
		if m := partFirst.FindStringSubmatch(p); m != nil && part == "" {
			part, p = trim(m[1]), m[2]
		}
		// The third and later parts are genres and the like.
		if i > 1 || name != "" || junk.MatchString(p) {
			continue
		}
		if f := fold(p); f != show && len([]rune(f)) > 2 {
			name = f
		}
	}
	return number, part, name
}

// Showing is a programme of one show, for Judge.
type Showing struct {
	ID         ID
	Start, End time.Time
}

// touching is how far apart two showings of a block can be.
const touching = 20 * time.Minute

// Judge leaves out the name and the text of id if they don't name an episode,
// but are the guide's for the show as a whole. showings are of one show on one
// channel, by start.
func Judge(id ID, showings []Showing) ID {
	if blanket(id.Name, func(i ID) string { return i.Name }, showings) {
		id.Name = ""
	}
	if blanket(id.Text, func(i ID) string { return i.Text }, showings) {
		id.Text = ""
	}
	return id
}

// blanket says whether the guide uses a text for the show as a whole: two
// showings in a row that touch have it, or three and more that are over 30 % of all.
func blanket(text string, of func(ID) string, showings []Showing) bool {
	n, all, with := 0, 0, 0
	var start, last time.Time
	for i, s := range showings {
		// The guide may have one twice, with two titles.
		if i == 0 || !s.Start.Equal(start) {
			all++
		}
		start = s.Start
		if of(s.ID) != text || n > 0 && with == all {
			continue
		}
		if n++; n > 1 && with == all-1 && s.Start.Sub(last) <= touching {
			return true
		}
		with, last = all, s.End
	}
	return n >= 3 && n*10 > 3*all
}

func unescape(s string) string {
	return strings.ReplaceAll(html.UnescapeString(s), `\/`, "/")
}

var spelling = strings.NewReplacer("&", " und ", "ß", "ss")

// fold makes texts comparable: lower case, and a space for everything that
// isn't a letter or a digit.
func fold(s string) string {
	s = spelling.Replace(strings.ToLower(s))
	return strings.Join(strings.FieldsFunc(s, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) && !unicode.IsMark(r) }), " ")
}

func hash(s string) string {
	if s == "" {
		return ""
	}
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:8])
}

func trim(digits string) string {
	if t := strings.TrimLeft(digits, "0"); t != "" {
		return t
	}
	return "0"
}

// Title is a title without numbers and marks, as people write it.
func Title(title string) string {
	t, _, _, _ := readTitle(unescape(title))
	return cmp.Or(t, title)
}

// FamilyTitle is the name of a title's family as people write it, or the
// title if it has none.
func FamilyTitle(title string) string {
	t := Title(title)
	if at := familyMark.FindStringIndex(t); at != nil {
		t = t[:at[0]]
	}
	return t
}

// familyMark is what is between the name of a family and its member.
var familyMark = regexp.MustCompile(`\s*:\s+|\s+[-–]\s+`)

// Family splits a title like "Detectives: The Key" into the folded name of a
// family and its member. Whether it is one only people can tell.
func Family(title string) (first, member string, ok bool) {
	t := Title(title)
	at := familyMark.FindStringIndex(t)
	if at == nil {
		return "", "", false
	}
	first, member = fold(t[:at[0]]), fold(t[at[1]:])
	if first == "" || member == "" {
		return "", "", false
	}
	return first, member, true
}

// Lasting leaves what still means the same episode after a long time: a part
// or a number without a season comes back with the next one.
func (id ID) Lasting() ID {
	var keep []string
	for _, n := range strings.Split(id.Number+"|"+id.Also, "|") {
		if seasoned(n) {
			keep = append(keep, n)
		}
	}
	id.Number, id.Also = pick(keep...)
	if id.Number == "" && id.Name == "" {
		id.Part = ""
	}
	return id
}
