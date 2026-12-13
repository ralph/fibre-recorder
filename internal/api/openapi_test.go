package api

import (
	"maps"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// readSpec reads api/openapi.yaml. Its layout is fixed (paths at two spaces,
// methods at four), so line scans are enough and the module needs no YAML
// library.
func readSpec(t *testing.T) []string {
	t.Helper()
	b, err := os.ReadFile("../../api/openapi.yaml")
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(string(b), "\n")
}

// specOperations maps "METHOD /path" to whether the operation needs no token
// (`security: []`).
func specOperations(t *testing.T) map[string]bool {
	pathLine := regexp.MustCompile(`^  (/\S*):$`)
	methodLine := regexp.MustCompile(`^    (get|put|post|patch|delete):`)
	ops := map[string]bool{}
	inPaths, path, op := false, "", ""
	for _, line := range readSpec(t) {
		switch {
		case line == "paths:":
			inPaths = true
		case inPaths && line != "" && !strings.HasPrefix(line, " "):
			inPaths = false
		case !inPaths:
		case pathLine.MatchString(line):
			path = pathLine.FindStringSubmatch(line)[1]
		case methodLine.MatchString(line):
			op = strings.ToUpper(methodLine.FindStringSubmatch(line)[1]) + " " + path
			ops[op] = false
		case line == "      security: []":
			ops[op] = true
		}
	}
	return ops
}

func TestRoutesMatchOpenAPI(t *testing.T) {
	routes := map[string]bool{}
	for _, r := range (&server{}).routes() {
		routes[r.method+" "+r.path] = r.access != token
	}
	spec := specOperations(t)
	if len(spec) == 0 {
		t.Fatal("no operations found in the spec")
	}
	if !maps.Equal(routes, spec) {
		t.Errorf("routes and api/openapi.yaml differ (true: no token)\nroutes: %v\nspec:   %v", routes, spec)
	}
}

func TestProblemCodesMatchOpenAPI(t *testing.T) {
	enumLine := regexp.MustCompile(`^            - ([a-z_]+)$`) // only Problem.code lists its enum this way
	var spec, code []string
	for _, line := range readSpec(t) {
		if m := enumLine.FindStringSubmatch(line); m != nil {
			spec = append(spec, m[1])
		}
	}
	for _, c := range problemCodes {
		code = append(code, string(c))
	}
	slices.Sort(spec)
	slices.Sort(code)
	if !slices.Equal(spec, code) {
		t.Errorf("problem codes differ\ncode: %v\nspec: %v", code, spec)
	}
}
