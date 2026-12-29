package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"
)

// spy replaces the commands behind main with ones that note how they were called.
func spy(t *testing.T, answer any, err error) *[]any {
	t.Helper()
	calls := &[]any{}
	old := commands
	t.Cleanup(func() { commands = old })
	commands.start = func(o StartOptions) (any, error) { *calls = append(*calls, "start", o); return answer, err }
	commands.serve = func(o StartOptions) error { *calls = append(*calls, "serve", o); return err }
	commands.status = func(d string, n int) (any, error) { *calls = append(*calls, "status", d, n); return answer, err }
	commands.setBudget = func(d string, mb int, keepUse bool) (any, error) {
		*calls = append(*calls, "set-budget", d, mb, keepUse)
		return answer, err
	}
	commands.stop = func(r string) (any, error) { *calls = append(*calls, "stop", r); return answer, err }
	commands.list = func(r string) (any, error) { *calls = append(*calls, "list", r); return answer, err }
	commands.end = func(r string, g, l time.Duration) (any, error) {
		*calls = append(*calls, "end", r, g, l)
		return answer, err
	}
	return calls
}

func oneLine(t *testing.T, out *bytes.Buffer) map[string]any {
	t.Helper()
	s := out.String()
	if !strings.HasSuffix(s, "\n") || strings.Count(s, "\n") != 1 {
		t.Fatalf("not exactly one line: %q", s)
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(s), &m); err != nil {
		t.Fatalf("not JSON: %q: %v", s, err)
	}
	return m
}

var startWords = []string{"--record", "R", "--dir", "D", "--label", "V", "--upstream", "S",
	"--budget-mb", "4096", "--builds", "count-not", "--limit-cmd", "lim \"$1\"", "--usage-cmd", "use"}

func TestUsageErrorsExit2(t *testing.T) {
	with := func(words ...string) []string { return append(append([]string{"start"}, startWords...), words...) }
	for _, argv := range [][]string{
		nil, {"nonsense"}, {"--nonsense"}, {"start"}, {"serve"}, {"status"}, {"set-budget"}, {"end"},
		{"status", "--dir", "D", "extra"}, {"status", "--dir", "D", "--since", "-1"},
		{"status", "--dir", "D", "--unknown"}, {"set-budget", "--dir", "D"},
		{"set-budget", "--dir", "D", "--budget-mb", "0"}, {"set-budget", "--dir", "D", "--budget-mb", "x"},
		{"set-budget", "--dir", "D", "--budget-mb", "512", "--unknown"},
		{"end", "--record", "R", "--grace-s", "1"}, {"end", "--record", "R", "--limit-s", "1"},
		{"end", "--record", "R", "--grace-s", "-1", "--limit-s", "1"},
		{"end", "--record", "R", "--grace-s", "0", "--limit-s", "0"},
		with("--builds", "maybe"), with("--dir", ""), with("--budget-mb", "0"), with("tail"),
		{"stop"}, {"list"}, with("--count-only"),
		{"start", "--record", "R", "--dir", "D", "--label", "V", "--upstream", "S", "--count-only", "--builds", "refuse"},
		{"start", "--record", "R", "--dir", "D", "--label", "V", "--upstream", "S", "--count-only", "--limit-cmd", "x"},
		{"start", "--record", "R", "--dir", "D", "--label", "V", "--upstream", "S", "--count-only", "--usage-cmd", "x"},
		{"start", "--record", "R", "--dir", "D", "--label", "V", "--upstream", "S", "--count-only", "--budget-mb", "0"},
	} {
		calls := spy(t, nil, nil)
		var out bytes.Buffer
		if code := run(argv, &out); code != 2 {
			t.Errorf("%q: exit %d, want 2", argv, code)
		}
		if m := oneLine(t, &out); m["ok"] != false || m["error"] != "usage" || m["text"] == "" {
			t.Errorf("%q: answer %v", argv, m)
		}
		if len(*calls) != 0 {
			t.Errorf("%q: a command ran: %v", argv, *calls)
		}
	}
}

func TestEachCommandsFlagsParse(t *testing.T) {
	o := StartOptions{Record: "R", Dir: "D", Label: "V", Upstream: "S", BudgetMB: 4096,
		Builds: "count-not", LimitCmd: "lim \"$1\"", UsageCmd: "use"}
	kept := o
	kept.Keep = true
	quick := o
	quick.IdleEvery = 3 * time.Second
	counting := StartOptions{Record: "R", Dir: "D", Label: "V", Upstream: "S", CountOnly: true}
	for _, c := range []struct {
		argv []string
		want []any
	}{
		{[]string{"start", "--record", "R", "--dir", "D", "--label", "V", "--upstream", "S", "--count-only"}, []any{"start", counting}},
		{serveArgs(counting), []any{"serve", counting}},
		{[]string{"stop", "--record", "R"}, []any{"stop", "R"}},
		{[]string{"list", "--record", "R"}, []any{"list", "R"}},
		{append([]string{"start"}, startWords...), []any{"start", o}},
		{append(append([]string{"start"}, startWords...), "--keep"), []any{"start", kept}},
		{serveArgs(o), []any{"serve", o}},
		{serveArgs(kept), []any{"serve", kept}},
		{serveArgs(quick), []any{"serve", quick}},
		{append(append([]string{"start"}, startWords...), "--idle-every", "3s"), []any{"start", quick}},
		{[]string{"status", "--dir", "D"}, []any{"status", "D", 0}},
		{[]string{"status", "--dir", "D", "--since", "7"}, []any{"status", "D", 7}},
		{[]string{"set-budget", "--dir", "D", "--budget-mb", "512"}, []any{"set-budget", "D", 512, false}},
		{[]string{"set-budget", "--dir", "D", "--budget-mb", "512", "--keep-use"}, []any{"set-budget", "D", 512, true}},
		{[]string{"end", "--record", "R", "--grace-s", "0", "--limit-s", "2"}, []any{"end", "R", time.Duration(0), 2 * time.Second}},
	} {
		calls := spy(t, nil, nil)
		var out bytes.Buffer
		if code := run(c.argv, &out); code != 0 {
			t.Errorf("%q: exit %d: %s", c.argv, code, out.String())
		}
		if !reflect.DeepEqual(*calls, c.want) {
			t.Errorf("%q: called %v, want %v", c.argv, *calls, c.want)
		}
		if m := oneLine(t, &out); m["ok"] != true {
			t.Errorf("%q: answer %v", c.argv, m)
		}
	}
}

func TestTheAnswerIsOneLine(t *testing.T) {
	status := []string{"status", "--dir", "D"}
	for _, c := range []struct {
		answer any
		err    error
		code   int
		want   string
	}{
		{SetBudgetAnswer{AgentMB: 7}, nil, 0, `{"ok":true,"agentMb":7}`},
		{map[string]any{}, nil, 0, `{"ok":true}`},
		{StatusAnswer{BudgetMB: ptr(8192), AgentMB: ptr(7168), Containers: []ContainerLine{{Name: "db", MB: 1024, State: "running"}},
			Notices: []Note{{N: 3, Kind: "container-oom", Name: "db", MB: 1024}}}, nil, 0,
			`{"ok":true,"budgetMb":8192,"agentMb":7168,"containers":[{"name":"db","mb":1024,"state":"running"}],"notices":[{"n":3,"kind":"container-oom","name":"db","mb":1024}]}`},
		{EndAnswer{Ended: []string{"a"}, Left: []string{}}, nil, 0, `{"ok":true,"ended":["a"],"left":[]}`},
		{StartAnswer{Socket: "D/a/d", Ended: []string{}, Remount: []string{}}, nil, 0, `{"ok":true,"socket":"D/a/d","ended":[],"remount":[]}`},
		{nil, &Failure{Code: "held", Text: "two\nlines", Extra: map[string]any{"containersMb": 1024}}, 1,
			`{"ok":false,"error":"held","text":"two\nlines","containersMb":1024}`},
		{nil, &Refusal{Code: "limit-failed", Text: "no"}, 1, `{"ok":false,"error":"limit-failed","text":"no"}`},
		{nil, errors.New("odd"), 1, `{"ok":false,"error":"failed","text":"odd"}`},
	} {
		spy(t, c.answer, c.err)
		var out bytes.Buffer
		if code := run(status, &out); code != c.code {
			t.Errorf("exit %d, want %d", code, c.code)
		}
		oneLine(t, &out)
		if got := strings.TrimSuffix(out.String(), "\n"); got != c.want {
			t.Errorf("got  %s\nwant %s", got, c.want)
		}
	}
}

func TestVersionNamesTheTag(t *testing.T) {
	old := version
	t.Cleanup(func() { version = old })
	version = "v9.9.9"
	var out bytes.Buffer
	if code := run([]string{"--version"}, &out); code != 0 || out.String() != "docker-gate v9.9.9\n" {
		t.Errorf("exit %d, %q", code, out.String())
	}
}

func ptr[T any](v T) *T { return &v }
