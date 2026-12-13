package api

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

const specFile = "../../api/openapi.yaml"

// specOperations reads "METHOD /path" for every operation in the spec. The
// file's layout is fixed (paths at two spaces, methods at four), so a line
// scan is enough and the module needs no YAML library.
func specOperations(t *testing.T) []string {
	t.Helper()
	b, err := os.ReadFile(specFile)
	if err != nil {
		t.Fatal(err)
	}
	pathLine := regexp.MustCompile(`^  (/\S*):$`)
	methodLine := regexp.MustCompile(`^    (get|put|post|patch|delete):`)
	var ops []string
	inPaths, path := false, ""
	for _, line := range strings.Split(string(b), "\n") {
		switch {
		case line == "paths:":
			inPaths = true
		case inPaths && line != "" && !strings.HasPrefix(line, " "):
			inPaths = false
		case inPaths:
			if m := pathLine.FindStringSubmatch(line); m != nil {
				path = m[1]
			} else if m := methodLine.FindStringSubmatch(line); m != nil {
				ops = append(ops, strings.ToUpper(m[1])+" "+path)
			}
		}
	}
	slices.Sort(ops)
	return ops
}

func TestRoutesMatchOpenAPI(t *testing.T) {
	var routes []string
	for _, r := range (&server{}).routes() {
		routes = append(routes, r.method+" "+r.path)
	}
	slices.Sort(routes)
	spec := specOperations(t)
	if len(spec) == 0 {
		t.Fatal("no operations found in the spec")
	}
	if !slices.Equal(routes, spec) {
		t.Errorf("routes and api/openapi.yaml differ\nroutes: %v\nspec:   %v", routes, spec)
	}
}

func TestProblemCodesAreInOpenAPI(t *testing.T) {
	b, err := os.ReadFile(specFile)
	if err != nil {
		t.Fatal(err)
	}
	spec := string(b)
	files, _ := filepath.Glob("*.go")
	used := regexp.MustCompile(`problem\(w, http\.Status\w+, "([a-z_]+)"`)
	found := 0
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		src, _ := os.ReadFile(f)
		for _, m := range used.FindAllStringSubmatch(string(src), -1) {
			found++
			if !strings.Contains(spec, "            - "+m[1]+"\n") {
				t.Errorf("%s: problem code %q is missing from the Problem.code enum", f, m[1])
			}
		}
	}
	if found < 10 {
		t.Errorf("found only %d problem codes: did the call shape change?", found)
	}
}
