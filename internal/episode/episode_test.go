package episode

import (
	"strings"
	"testing"
	"time"
)

func TestRead(t *testing.T) {
	for _, c := range []struct{ title, sub, field, show, number, name string }{
		{"Harbour Lane", "", "", "harbour lane", "", ""},
		{"Harbour Lane (3741)", "", "", "harbour lane", "#3741", ""},
		{"Harbour Lane (0042) (Wh.)", "", "", "harbour lane", "#42", ""},
		{"The Long Island (2/6)", "", "", "the long island", "2", ""},
		{`The Long Island (2\/6)`, "", "", "the long island", "2", ""},
		{"Harbour Lane - Folge 15", "", "", "harbour lane", "#15", ""},
		{"Harbour Lane S2 E05", "", "", "harbour lane", "S2E5", ""},
		{"S02E05 Harbour Lane", "", "", "harbour lane", "S2E5", ""},
		{"S02E05", "", "", "s02e05", "", ""},
		{"Harbour Lane (S02/E05)", "", "", "harbour lane", "S2E5", ""},
		{"Evening Report vom 3.1.2027", "", "", "evening report", "3.1.", ""},
		{"LIVE: Cat &amp; Dog!!!", "", "", "cat und dog", "", ""},
		{"Cat und Dog", "", "", "cat und dog", "", ""},
		{"24", "", "", "24", "", ""},
		{"***", "", "", "***", "", ""},
		{"Folge 7", "", "", "folge 7", "", ""},
		{"Harbour Lane", "S11/E8 ║ The Risk ║ Hospital series ║ USA ║ 2015 ║ 12", "", "harbour lane", "S11E8", "the risk"},
		{"Harbour Lane", "E11S5 ║ The Risk", "", "harbour lane", "S5E11", "the risk"},
		{"Harbour Lane", "(12) ║ The Risk", "", "harbour lane", "#12", "the risk"},
		{"Harbour Lane", "Folge 12: The Risk", "", "harbour lane", "#12", "the risk"},
		{"Harbour Lane", "The Risk", "", "harbour lane", "", "the risk"},
		{"Harbour Lane", "Harbour Lane", "", "harbour lane", "", ""},
		{"Harbour Lane", "Logo Harbour Lane", "", "harbour lane", "", ""},
		{"Harbour Lane", "harbour_lane_1920.jpg", "", "harbour lane", "", ""},
		{"Harbour Lane (7)", "", "S01E05", "harbour lane", "S1E5", ""},
		{"Harbour Lane (7)", "S1/E5", "", "harbour lane", "S1E5", ""},
		{"Harbour Lane (1/2)", "", "S01E05", "harbour lane", "S1E5 1", ""},
		{"Harbour Lane", "", "S01E05 Part 1", "harbour lane", "S1E5 1", ""},
		{"Harbour Lane", "", "S01E05 (2/2)", "harbour lane", "S1E5 2", ""},
		{"Harbour Lane", "", "E05 Part 1", "harbour lane", "#5 1", ""},
		{"Harbour Lane", "", "Season 2, Part 1", "harbour lane", "?season 2 1", ""},
		{"Harbour Lane", "", "Staffel 1, Folge 5", "harbour lane", "S1E5", ""},
		{"Harbour Lane", "", "Episode 5 (Season 2)", "harbour lane", "S2E5", ""},
		{"Harbour Lane", "Staffel 2, Folge 5: The Risk", "", "harbour lane", "S2E5", "the risk"},
		{"Harbour Lane", "", "Folge 3", "harbour lane", "#3", ""},
		{"Harbour Lane", "", "Episode 3, Teil 2", "harbour lane", "#3 2", ""},
		{"Harbour Lane", "", "2018", "harbour lane", "#2018", ""},
		{"Harbour Lane S01E05 Teil 2", "", "", "harbour lane", "S1E5 2", ""},
		{"Harbour Lane, Teil 2", "", "", "harbour lane", "2", ""},
		{"Harbour Lane", "S1/E5 ║ Teil 2: The Risk", "", "harbour lane", "S1E5 2", "the risk"},
		{"Harbour Lane", "Teil 2: The Risk", "", "harbour lane", "2", "the risk"},
		{"Harbour Lane", "", "E05", "harbour lane", "#5", ""},
		{"Harbour Lane (2018)", "2018", "", "harbour lane", "", ""},
		{"Harbour Lane", "(2018)", "", "harbour lane", "", ""},
		{"Harbour Lane", "16", "", "harbour lane", "", ""},
		{"Harbour Lane (7)", "", "Season 2", "harbour lane", "#7", ""},
		{"Harbour Lane vom 3.1.", "Folge 12", "", "harbour lane", "#12", ""},
		{"Harbour Lane", "", "Season One, Five", "harbour lane", "?season one five", ""},
	} {
		r := Read(Programme{Title: c.title, Subtitle: c.sub, Episode: c.field})
		if r.Show != c.show || strings.TrimSpace(r.ID.Number+" "+r.ID.Part) != c.number || r.ID.Name != c.name || r.Repeat != strings.Contains(c.title, "(Wh.)") {
			t.Errorf("%q, %q, %q: %+v", c.title, c.sub, c.field, r)
		}
	}
	if r := Read(Programme{Title: "Harbour Lane (7)", Subtitle: "S01/E05", Episode: "E05"}); r.ID.Number != "S1E5" || r.ID.Also != "#5|#7" {
		t.Errorf("%+v", r)
	}
	a, b := Read(Programme{Title: "A", Description: "Bob  loses his keys."}), Read(Programme{Title: "A", Description: "Bob loses his keys"})
	if a.ID.Text == "" || a.ID != b.ID || Read(Programme{Title: "A", Description: "..."}).ID.Text != "" {
		t.Errorf("%+v %+v", a, b)
	}
}

func TestCompare(t *testing.T) {
	for _, c := range []struct {
		a, b ID
		want Verdict
	}{
		{ID{}, ID{}, Unclear},
		{ID{Number: "S1E5"}, ID{Number: "S1E5"}, Same},
		{ID{Number: "S1E5"}, ID{Number: "S1E6", Text: "x"}, Other},
		{ID{Number: "S1E5", Text: "x"}, ID{Number: "S1E6", Text: "x"}, Other},
		{ID{Number: "S2E5"}, ID{Number: "#105"}, Unclear},
		{ID{Part: "1"}, ID{Number: "#1"}, Unclear},
		{ID{Part: "1"}, ID{Part: "1"}, Same},
		{ID{Number: "S1E5", Part: "1"}, ID{Number: "S1E5", Part: "2"}, Other},
		{ID{Part: "1"}, ID{Part: "2"}, Other},
		{ID{Number: "3.1."}, ID{Number: "4.1."}, Other},
		{ID{Number: "S1E1", Name: "part one"}, ID{Number: "S1E1", Name: "part two"}, Unlike},
		{ID{Name: "the risk"}, ID{Name: "the risk", Text: "x"}, Same},
		{ID{Name: "the risk", Text: "x"}, ID{Name: "the chance", Text: "x"}, Unlike},
		{ID{Number: "?season 2"}, ID{Number: "?season 2"}, Unclear},
		{ID{Number: "?season 2", Text: "x"}, ID{Number: "?season 2", Text: "x"}, Same},
		{ID{Text: "x"}, ID{Text: "x"}, Same},
		{ID{Text: "x"}, ID{Text: "y"}, Unlike},
		{ID{Number: "#12", Also: "#3741"}, ID{Number: "#3741"}, Same},
		{ID{Number: "#12", Also: "#3741"}, ID{Number: "#3742"}, Other},
		{ID{Number: "S1E5", Also: "#5"}, ID{Number: "#5"}, Same},
		{ID{Number: "S1E5", Also: "#5"}, ID{Number: "#4"}, Other},
		{ID{Number: "S1E5", Also: "#5"}, ID{Number: "S1E5", Also: "#105"}, Same},
		{ID{Number: "S1E5", Also: "#5"}, ID{Number: "S1E6", Also: "#5"}, Other},
	} {
		if got, back := Compare(c.a, c.b), Compare(c.b, c.a); got != c.want || back != c.want {
			t.Errorf("%+v, %+v: %v and %v, want %v", c.a, c.b, got, back, c.want)
		}
	}
}

func TestJudge(t *testing.T) {
	t0 := time.Date(2027, 1, 1, 18, 0, 0, 0, time.UTC)
	// Half an hour each, one letter per text, "-" for something else on air.
	for _, c := range []struct {
		texts string
		kept  bool
	}{
		{"a", true},
		{"abc", true},
		{"aab", false},
		{"a-a", true}, // a repeat after something else
		{"a--a", true},
		{"a--a--a", false}, // all there is
		{"a--a--abcdefgh", true},
	} {
		var showings []Showing
		for i, r := range c.texts {
			start := t0.Add(time.Duration(i) * 30 * time.Minute)
			if r != '-' {
				showings = append(showings, Showing{ID{Name: string(r), Text: string(r)}, start, start.Add(30 * time.Minute)})
			}
		}
		id := ID{Number: "#1", Name: "a", Text: "a"}
		want := ID{Number: "#1"}
		if c.kept {
			want = id
		}
		if got := Judge(id, showings); got != want {
			t.Errorf("%s: %+v", c.texts, got)
		}
	}
}

// A guide that has every showing under two titles says the same as with one.
func TestJudgeDoubled(t *testing.T) {
	t0 := time.Date(2027, 1, 1, 18, 0, 0, 0, time.UTC)
	var showings []Showing
	for i, r := range "abacad" {
		start := t0.Add(time.Duration(i) * time.Hour)
		s := Showing{ID{Text: string(r)}, start, start.Add(30 * time.Minute)}
		showings = append(showings, s, s)
	}
	if Judge(ID{Text: "a"}, showings).Text != "" || Judge(ID{Text: "b"}, showings).Text == "" {
		t.Error("counted twice")
	}
}

// Two showings with the same text and another episode between them are an
// episode and its repeat, however short they are.
func TestJudgeShort(t *testing.T) {
	t0 := time.Date(2027, 1, 1, 18, 0, 0, 0, time.UTC)
	var showings []Showing
	for i, r := range "aba" {
		start := t0.Add(time.Duration(i) * 10 * time.Minute)
		showings = append(showings, Showing{ID{Text: string(r)}, start, start.Add(10 * time.Minute)})
	}
	if Judge(ID{Text: "a"}, showings).Text == "" {
		t.Error("the text names the episode")
	}
}

func FuzzRead(f *testing.F) {
	f.Add("LIVE: A (1/2) (Wh.)", "S1/E2 ║ B", "x", "1")
	f.Fuzz(func(t *testing.T, title, sub, desc, field string) {
		p := Programme{title, sub, desc, field}
		r := Read(p)
		if r != Read(p) || Compare(r.ID, r.ID) == Other {
			t.Errorf("%+v", r)
		}
	})
}

func BenchmarkRead(b *testing.B) {
	p := Programme{"Harbour Lane (3741)", "S11/E8 ║ The Risk ║ Hospital series ║ USA ║ 2015", strings.Repeat("A longer text about it. ", 20), ""}
	b.ReportAllocs()
	for b.Loop() {
		Read(p)
	}
}

func TestFamily(t *testing.T) {
	for title, want := range map[string]string{
		"Detectives: The Key":        "detectives/the key",
		"Detectives – The Key (2/3)": "detectives/the key",
		"LIVE: Detectives - The Key": "detectives/the key",
		"Cat &amp; Dog: Up the Tree": "cat und dog/up the tree",
		"Detectives":                 "",
		"12:30":                      "",
		": The Key":                  "",
		"Semi-detached":              "",
	} {
		first, member, ok := Family(title)
		if got := strings.Trim(first+"/"+member, "/"); got != want || ok != (want != "") {
			t.Errorf("%s: %q, %v, want %q", title, got, ok, want)
		}
	}
}

func TestLasting(t *testing.T) {
	for _, test := range []struct{ id, want ID }{
		{ID{Number: "S1E5", Also: "#5"}, ID{Number: "S1E5"}},
		{ID{Number: "#1", Part: "1"}, ID{}},
		{ID{Number: "#1", Part: "1", Name: "the key"}, ID{Part: "1", Name: "the key"}},
		{ID{Number: "3.1.", Text: "abc"}, ID{Text: "abc"}},
	} {
		if got := test.id.Lasting(); got != test.want {
			t.Errorf("%+v: %+v, want %+v", test.id, got, test.want)
		}
	}
}
