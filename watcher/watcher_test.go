package watcher

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"log"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const header = "2|ripencc|1|2|19700101|20261221|+0100\n"

func TestParseStats(t *testing.T) {
	snap, err := parseStats(strings.NewReader(header +
		"ripencc|*|asn|*|4|summary\n" +
		"ripencc|DE|ipv4|1.2.3.0|256|20200101|allocated|x\n" +
		"ripencc|DE|asn|10|2|20200102|allocated|x\n" +
		"ripencc||asn|20|1||available\n" +
		"ripencc||asn|21|1||reserved\n" +
		"ripencc|DE|asn|65536|1|20200102|allocated|x\n"))
	if err != nil {
		t.Fatal(err)
	}
	if snap.Date != "2026-12-21" || len(snap.Records) != 4 {
		t.Fatalf("got %+v", snap)
	}
	if r := snap.Records[11]; r.Registered != "2020-01-02" || r.Holder.Country != "DE" {
		t.Fatalf("got %+v", r)
	}
}

func TestParseStatsRejectsTruncated(t *testing.T) {
	for _, in := range []string{"", strings.Replace(header, "20261221", "20261399", 1), header, header + "ripencc|*|asn|*|2|summary\nripencc||asn|20|1||available\n"} {
		if _, err := parseStats(strings.NewReader(in)); err == nil {
			t.Errorf("no error for %q", in)
		}
	}
}

func TestParseDatabase(t *testing.T) {
	a, err := parseAutnums(strings.NewReader("# note\n\naut-num: AS10\nas-name: TEN # c\nremarks: x\n org: no\norg: org-a-ripe\n\naut-num: AS70000\n"))
	if err != nil || len(a) != 1 || a[10] != (autnum{"TEN", "ORG-A-RIPE"}) {
		t.Fatalf("got %+v, %v", a, err)
	}
	o, err := parseOrgs(strings.NewReader("organisation: ORG-A-RIPE\norg-name: M\xfcller\n"))
	if err != nil || o["ORG-A-RIPE"] != "M\u00fcller" {
		t.Fatalf("got %+v, %v", o, err)
	}
}

func held(org string) Record {
	return Record{Status: "allocated", Holder: &Holder{Org: org, Name: org}}
}

func TestLifecycle(t *testing.T) {
	st := State{}
	step := func(date string, r Record, want string) Event {
		t.Helper()
		// AS2 is always present, so the state is never empty after the start.
		recs := map[int]Record{2: held("Z")}
		if r.Status != "" {
			recs[1] = r
		}
		ev := diff(&st, Snapshot{Date: date, Records: recs})
		if want == "" {
			if len(ev) != 0 {
				t.Fatalf("%s: unexpected %+v", date, ev)
			}
			return Event{}
		}
		if len(ev) != 1 || ev[0].Type != want {
			t.Fatalf("%s: got %+v, want %s", date, ev, want)
		}
		return ev[0]
	}
	step("2026-01-01", held("A"), "")
	step("2026-01-01", held("A"), "")
	step("2026-01-02", held(""), "") // holder missing for a day
	step("2026-01-03", held("B"), HolderChanged)
	step("2026-01-04", Record{Status: "reserved"}, Freed)
	step("2026-01-05", Record{Status: "available"}, Available)
	if e := st.ASNs[1]; e.FreedOn != "2026-01-04" || e.StatusOn != "2026-01-05" || e.Previous.Org != "B" {
		t.Fatalf("got %+v", e)
	}
	step("2026-01-06", Record{Status: "available"}, "")
	e := step("2026-01-07", held("C"), Reassigned)
	if e.From.Org != "B" || e.To.Org != "C" {
		t.Fatalf("got %+v", e)
	}
	if e := st.ASNs[1]; e.Previous != nil || e.FreedOn != "" {
		t.Fatalf("got %+v", e)
	}
	step("2026-01-08", Record{}, LeftRegion)
	step("2026-01-09", held("D"), EnteredRegion)
}

func TestMergeEvents(t *testing.T) {
	tr := []Event{{ASN: 1, Date: "2026-01-10", Type: Transferred, From: &Holder{Name: "A"}, To: &Holder{Name: "B"}}}
	found := []Event{
		{ASN: 1, Date: "2026-01-11", Type: HolderChanged}, // explained by transfer
		{ASN: 1, Date: "2026-03-11", Type: HolderChanged},
		{ASN: 2, Date: "2026-01-01", Type: Freed},
	}
	got := mergeEvents(nil, found, tr)
	if len(got) != 3 || got[0].ASN != 2 {
		t.Fatalf("got %+v", got)
	}
	if again := mergeEvents(got, found, tr); len(again) != 3 {
		t.Fatalf("not idempotent: %+v", again)
	}
}

func TestUpdateFillsLateHolder(t *testing.T) {
	dir := t.TempDir()
	run := func(date string, r Record) {
		t.Helper()
		if err := update(dir, Snapshot{Date: date, Records: map[int]Record{1: r}}, nil); err != nil {
			t.Fatal(err)
		}
	}
	run("2026-01-01", Record{Status: "available"})
	run("2026-01-02", held(""))
	run("2026-01-03", held("\u00dc"))
	raw, err := os.ReadFile(filepath.Join(dir, "events.json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.ContainsFunc(string(raw), func(r rune) bool { return r > 127 }) {
		t.Fatal("output is not ASCII")
	}
	var ev []Event
	if err := json.Unmarshal(raw, &ev); err != nil {
		t.Fatal(err)
	}
	if len(ev) != 1 || ev[0].Type != Assigned || ev[0].Date != "2026-01-02" || ev[0].To.Org != "\u00dc" {
		t.Fatalf("got %+v", ev)
	}
	if err := update(dir, Snapshot{Date: "2025-01-01"}, nil); err == nil {
		t.Fatal("older snapshot accepted")
	}
}

func TestFetch(t *testing.T) {
	fastRetry(t)
	calls, sent := 0, 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if r.Header.Get("If-Modified-Since") == "" {
			sent++
		}
		http.ServeContent(w, r, "x", time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), strings.NewReader("body"))
	}))
	defer srv.Close()
	path := filepath.Join(t.TempDir(), "x")
	for range 2 {
		if err := fetch(context.Background(), srv.URL, path); err != nil {
			t.Fatal(err)
		}
	}
	if b, _ := os.ReadFile(path); string(b) != "body" || calls != 3 || sent != 1 {
		t.Fatalf("body %q, calls %d, full downloads %d", b, calls, sent)
	}
}

func fastRetry(t *testing.T) {
	old := retryDelay
	retryDelay = 0
	t.Cleanup(func() { retryDelay = old })
}

func zip(s string) string {
	var b bytes.Buffer
	w := gzip.NewWriter(&b)
	io.WriteString(w, s)
	w.Close()
	return b.String()
}

// goodFiles returns a consistent set of source files by URL path.
func goodFiles() map[string]string {
	return map[string]string{
		statsPath: header + "ripencc|*|asn|*|4|summary\n" +
			"ripencc|DE|asn|10|1|20200102|allocated|x\n" +
			"ripencc|FR|asn|11|1|20200102|allocated|x\n" +
			"ripencc||asn|20|1||available\n" +
			"ripencc||asn|21|1||reserved\n",
		autnumPath: zip("aut-num: AS10\nas-name: TEN\norg: ORG-A-RIPE\n\naut-num: AS11\nas-name: ELEVEN\norg: ORG-GONE-RIPE\n"),
		orgPath:    zip("organisation: ORG-A-RIPE\norg-name: Company A\n"),
		transfersPath: `{"transfers":[
			{"transfer_date":"2026-01-01T19:00:00Z","type":"RESOURCE_TRANSFER"},
			{"transfer_date":"2026-01-02T19:00:00Z","type":"RESOURCE_TRANSFER",
			 "asns":{"transfer_set":[{"start":10,"end":10}]},
			 "source_organization":{"name":"Old","country_code":"US"},
			 "recipient_organization":{"name":"Company A","country_code":"DE"},
			 "source_rir":"ARIN","recipient_rir":"RIPE NCC"}]}`,
	}
}

func serve(t *testing.T, h http.HandlerFunc) {
	t.Helper()
	fastRetry(t)
	srv := httptest.NewServer(h)
	old := baseURL
	baseURL = srv.URL
	t.Cleanup(func() { srv.Close(); baseURL = old })
}

func serveFiles(t *testing.T, files map[string]string) {
	t.Helper()
	serve(t, func(w http.ResponseWriter, r *http.Request) {
		body, ok := files[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		io.WriteString(w, body)
	})
}

func TestRunOnce(t *testing.T) {
	serveFiles(t, goodFiles())
	dir := t.TempDir()
	if code := Run(context.Background(), []string{"-once", "-data", dir}, io.Discard); code != 0 {
		t.Fatalf("exit code %d", code)
	}
	var st State
	if err := readJSON(filepath.Join(dir, "state.json"), &st); err != nil {
		t.Fatal(err)
	}
	if h := st.ASNs[10].Holder; h.Name != "Company A" || h.Org != "ORG-A-RIPE" || h.Country != "DE" {
		t.Errorf("AS10: got %+v", h)
	}
	if h := st.ASNs[11].Holder; h.Name != "ELEVEN" {
		t.Errorf("AS11 should fall back to as-name, got %+v", h)
	}
	var free struct{ ASNs []FreeASN }
	if err := readJSON(filepath.Join(dir, "free.json"), &free); err != nil {
		t.Fatal(err)
	}
	if len(free.ASNs) != 2 || free.ASNs[0].ASN != 20 || free.ASNs[1].Status != "reserved" {
		t.Errorf("free: got %+v", free)
	}
	var ev []Event
	if err := readJSON(filepath.Join(dir, "events.json"), &ev); err != nil {
		t.Fatal(err)
	}
	if len(ev) != 1 || ev[0].From.Name != "Old" || ev[0].To.Name != "Company A" ||
		ev[0].Date != "2026-01-02" || ev[0].FromRIR != "ARIN" || ev[0].ToRIR != "RIPE NCC" {
		t.Errorf("events: got %+v", ev)
	}
}

func TestRunExitCodes(t *testing.T) {
	serveFiles(t, nil)
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	for _, c := range []struct {
		ctx  context.Context
		args []string
		want int
	}{
		{context.Background(), []string{"-h"}, 0},
		{context.Background(), []string{"-nope"}, 2},
		{context.Background(), []string{"-interval", "1s"}, 2},
		{context.Background(), []string{"once"}, 2},
		{context.Background(), []string{"-once", "-data", t.TempDir()}, 1},
		{canceled, []string{"-data", t.TempDir()}, 0},
	} {
		if got := Run(c.ctx, c.args, io.Discard); got != c.want {
			t.Errorf("%v: exit code %d, want %d", c.args, got, c.want)
		}
	}
}

func TestWatchKeepsGoingAfterFailure(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	calls := 0
	serve(t, func(w http.ResponseWriter, r *http.Request) {
		// Five attempts belong to the first check, so the sixth is the second.
		if calls++; calls == 6 {
			cancel()
		}
		http.NotFound(w, r)
	})
	watch(ctx, t.TempDir(), time.Millisecond)
	if calls < 6 {
		t.Fatalf("stopped after %d requests", calls)
	}
}

func TestCheckRejectsBadSources(t *testing.T) {
	for name, change := range map[string]func(map[string]string){
		"stats":             func(f map[string]string) { f[statsPath] = "x" },
		"aut-num not gzip":  func(f map[string]string) { f[autnumPath] = "x" },
		"aut-num truncated": func(f map[string]string) { f[autnumPath] = f[autnumPath][:30] },
		"aut-num empty":     func(f map[string]string) { f[autnumPath] = zip("") },
		"org not gzip":      func(f map[string]string) { f[orgPath] = "x" },
		"org empty":         func(f map[string]string) { f[orgPath] = zip("") },
		"transfers":         func(f map[string]string) { f[transfersPath] = "x" },
		"transfers empty":   func(f map[string]string) { f[transfersPath] = "{}" },
		"transfers date": func(f map[string]string) {
			f[transfersPath] = strings.Replace(f[transfersPath], "2026-01-02T", "x", 1)
		},
		"transfers missing": func(f map[string]string) { delete(f, transfersPath) },
	} {
		t.Run(name, func(t *testing.T) {
			files := maps.Clone(goodFiles())
			change(files)
			serveFiles(t, files)
			dir := t.TempDir()
			if err := check(context.Background(), dir); err == nil {
				t.Error("no error")
			}
			if _, err := os.Stat(filepath.Join(dir, "state.json")); err == nil {
				t.Error("state was written")
			}
		})
	}
}

func TestParseStatsRejectsBadRecords(t *testing.T) {
	for _, line := range []string{
		"ripencc|*|asn|*|x|summary",
		"ripencc||asn|20|1|",
		"ripencc||asn|x|1||available",
		"ripencc||asn|20|x||available",
		strings.Repeat("x", 70000),
	} {
		if _, err := parseStats(strings.NewReader(header + line + "\n")); err == nil {
			t.Errorf("no error for %.40q", line)
		}
	}
	if snap, err := parseStats(strings.NewReader("# note\n" + header + "ripencc|*|asn|*|1|summary\nripencc||asn|20|1||available\n")); err != nil || len(snap.Records) != 1 {
		t.Errorf("comment line: got %+v, %v", snap, err)
	}
}

func TestEachObjectSkipsLinesWithoutColon(t *testing.T) {
	o, err := parseOrgs(strings.NewReader("junk\norganisation: ORG-A-RIPE\norg-name: A\n"))
	if err != nil || o["ORG-A-RIPE"] != "A" {
		t.Fatalf("got %+v, %v", o, err)
	}
}

func TestLoadFileMissing(t *testing.T) {
	if _, err := loadFile(filepath.Join(t.TempDir(), "x"), false, parseOrgs); err == nil {
		t.Fatal("no error")
	}
}

func TestFetchErrors(t *testing.T) {
	serve(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/short" {
			w.Header().Set("Content-Length", "100")
		}
		io.WriteString(w, "body")
	})
	ctx := context.Background()
	dir := t.TempDir()
	if err := fetchOnce(ctx, "://bad", filepath.Join(dir, "a")); err == nil {
		t.Error("bad url accepted")
	}
	if err := fetchOnce(ctx, baseURL, filepath.Join(dir, "missing", "a")); err == nil {
		t.Error("missing directory accepted")
	}
	if err := fetchOnce(ctx, baseURL+"/short", filepath.Join(dir, "a")); err == nil {
		t.Error("truncated body accepted")
	}
	if left, _ := os.ReadDir(dir); len(left) != 0 {
		t.Errorf("files left behind: %v", left)
	}
	file := filepath.Join(dir, "file")
	os.WriteFile(file, nil, 0o644)
	if _, err := fetchAll(ctx, file); err == nil {
		t.Error("data path that is a file accepted")
	}
}

func TestUpdateErrors(t *testing.T) {
	snap := Snapshot{Date: "2026-01-01", Records: map[int]Record{1: {Status: "available"}}}
	for _, name := range []string{"state.json", "events.json"} {
		dir := t.TempDir()
		os.WriteFile(filepath.Join(dir, name), []byte("{"), 0o644)
		if err := update(dir, snap, nil); err == nil {
			t.Errorf("damaged %s accepted", name)
		}
	}
	// A directory in place of the file cannot be read or written.
	for _, name := range []string{"state.json", "free.json", "state.json.tmp", "events.json.tmp", "free.json.tmp"} {
		dir := t.TempDir()
		os.Mkdir(filepath.Join(dir, name), 0o755)
		if err := update(dir, snap, nil); err == nil {
			t.Errorf("no error with directory %s", name)
		}
	}
	if err := writeJSON(filepath.Join(t.TempDir(), "x"), make(chan int)); err == nil {
		t.Error("unsupported value accepted")
	}
}

func TestSameHolderIsNotAHolderChange(t *testing.T) {
	a := &Holder{Org: "ORG-A1-RIPE", Name: "Company A", Country: "DE"}
	event := func(asn int, to Holder) Event {
		return Event{ASN: asn, Date: "2026-01-01", Type: HolderChanged, From: a, To: &to}
	}
	in := []Event{
		event(1, Holder{Org: "ORG-A2-RIPE", Name: "COMPANY A", Country: "DE"}),
		event(2, Holder{Org: "ORG-A2-RIPE", Name: "Company A", Country: "FR"}),
		event(3, Holder{Org: "ORG-B1-RIPE", Name: "Company B", Country: "DE"}),
	}
	for _, got := range [][]Event{mergeEvents(nil, in, nil), mergeEvents(in, nil, nil), mergeEvents(in, in, nil)} {
		if len(got) != 3 || got[0].Type != OrgChanged || got[1].Type != HolderChanged || got[2].Type != HolderChanged {
			t.Errorf("got %+v", got)
		}
	}
}

func TestUpdateLogsOnlyRecordedEvents(t *testing.T) {
	var buf bytes.Buffer
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	dir := t.TempDir()
	first := []Event{{ASN: 9, Date: "2025-01-01", Type: Transferred, From: &Holder{Name: "X"}, To: &Holder{Name: "Y"}}}
	moved := append(first, Event{ASN: 1, Date: "2026-01-02", Type: Transferred, From: &Holder{Name: "A"}, To: &Holder{Name: "B"}})
	run := func(date string, a, b string, tr []Event) string {
		t.Helper()
		buf.Reset()
		if err := update(dir, Snapshot{Date: date, Records: map[int]Record{1: held(a), 2: held(b)}}, tr); err != nil {
			t.Fatal(err)
		}
		return buf.String()
	}
	if out := run("2026-01-01", "A", "C", first); strings.Contains(out, "AS9") {
		t.Errorf("import was logged line by line: %s", out)
	}
	out := run("2026-01-02", "B", "D", moved)
	if !strings.Contains(out, `AS1 transferred: "A" -> "B"`) || strings.Contains(out, "AS1 holder_changed") ||
		!strings.Contains(out, `AS2 holder_changed: "C" (C) -> "D" (D)`) || !strings.Contains(out, "2 new events") {
		t.Errorf("got %s", out)
	}
	if out := run("2026-01-02", "B", "D", moved); !strings.Contains(out, "0 new events") {
		t.Errorf("events repeated: %s", out)
	}
}

func TestDiffWithdrawn(t *testing.T) {
	st := State{ASNs: map[int]Entry{1: {Status: "available"}}}
	ev := diff(&st, Snapshot{Date: "2026-01-01", Records: map[int]Record{1: {Status: "reserved"}}})
	if len(ev) != 1 || ev[0].Type != Withdrawn {
		t.Fatalf("got %+v", ev)
	}
}

func TestFillHoldersOnlyTouchesNewestEvent(t *testing.T) {
	st := State{ASNs: map[int]Entry{1: {Status: "allocated", Holder: &Holder{Org: "B"}}}}
	ev := []Event{
		{ASN: 1, Type: Assigned, To: &Holder{}},
		{ASN: 1, Type: Reassigned, To: &Holder{}},
		{ASN: 1, Type: Transferred, To: &Holder{}},
	}
	fillHolders(ev, &st)
	if ev[0].To.Org != "" || ev[1].To.Org != "B" || ev[2].To.Org != "" {
		t.Fatalf("got %+v %+v %+v", ev[0].To, ev[1].To, ev[2].To)
	}
}

func TestLabelAndEscape(t *testing.T) {
	if got := label(&Holder{Name: "\u00dc"}); got != `"\u00dc"` {
		t.Errorf("label: got %s", got)
	}
	if got := label(nil); got != "-" {
		t.Errorf("label: got %s", got)
	}
	in := "a\u00dc\U0001F600"
	out := escape([]byte(`"` + in + `"`))
	var back string
	if err := json.Unmarshal(out, &back); err != nil || back != in || len(out) != 1+1+6+12+1 {
		t.Errorf("escape: got %s, %v", out, err)
	}
}
