package watcher

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// set replaces a package variable for the duration of a test.
func set[T any](t *testing.T, p *T, v T) {
	old := *p
	*p = v
	t.Cleanup(func() { *p = old })
}

func TestClientLimits(t *testing.T) {
	tr := httpClient.Transport.(*http.Transport)
	if httpClient.Timeout <= 0 || tr.ResponseHeaderTimeout <= 0 || tr.MaxResponseHeaderBytes <= 0 || !tr.DisableCompression {
		t.Fatalf("client has no limits: %+v", httpClient)
	}
	if !strings.HasPrefix(baseURL, "https://") {
		t.Fatalf("insecure base url %s", baseURL)
	}
}

func TestFetchRejectsBadResponses(t *testing.T) {
	set(t, &maxDownload, 10)
	serve(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/announced":
			io.WriteString(w, strings.Repeat("x", 11))
		case "/chunked":
			for range 11 {
				io.WriteString(w, "x")
				w.(http.Flusher).Flush()
			}
		case "/empty":
		case "/exact":
			io.WriteString(w, strings.Repeat("x", 10))
		case "/host":
			http.Redirect(w, r, "http://other.invalid/exact", http.StatusFound)
		case "/scheme":
			http.Redirect(w, r, "ftp://"+r.Host+"/exact", http.StatusFound)
		case "/loop":
			http.Redirect(w, r, "/loop", http.StatusFound)
		case "/moved":
			http.Redirect(w, r, "/exact", http.StatusFound)
		default:
			var code int
			fmt.Sscanf(r.URL.Path, "/%d", &code)
			w.WriteHeader(code)
		}
	})
	dir := t.TempDir()
	path := filepath.Join(dir, "x")
	for name, want := range map[string]string{
		"announced": "too large", "chunked": "too large", "empty": "empty file",
		"host": "refusing redirect", "scheme": "refusing redirect", "loop": "too many redirects",
		"201": "status 201", "204": "status 204", "206": "status 206", "302": "302", "304": "status 304",
		"403": "status 403", "404": "status 404", "429": "status 429", "500": "status 500", "503": "status 503",
	} {
		err := fetchOnce(context.Background(), baseURL+"/"+name, path)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: got %v, want %q", name, err, want)
		}
	}
	if left, _ := os.ReadDir(dir); len(left) != 0 {
		t.Errorf("files left behind: %v", left)
	}
	for _, name := range []string{"exact", "moved"} {
		if err := fetchOnce(context.Background(), baseURL+"/"+name, path); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	// A failed download must not touch the good copy.
	if err := fetchOnce(context.Background(), baseURL+"/chunked", path); err == nil {
		t.Error("oversized file accepted")
	}
	if b, _ := os.ReadFile(path); len(b) != 10 {
		t.Errorf("cached file changed: %q", b)
	}
}

func TestFetchIgnoresFutureModificationTime(t *testing.T) {
	serve(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Last-Modified", "Fri, 31 Dec 9999 23:59:59 GMT")
		io.WriteString(w, "body")
	})
	path := filepath.Join(t.TempDir(), "x")
	if err := fetchOnce(context.Background(), baseURL, path); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(path)
	if err != nil || st.ModTime().After(time.Now().Add(time.Minute)) {
		t.Fatalf("got %v, %v", st.ModTime(), err)
	}
}

func TestDamagedDownloadIsReplaced(t *testing.T) {
	files := goodFiles()
	good := files[statsPath]
	files[statsPath] = "<html>maintenance</html>"
	serve(t, func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "x", time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), strings.NewReader(files[r.URL.Path]))
	})
	dir := t.TempDir()
	if err := check(context.Background(), dir); err == nil {
		t.Fatal("html page accepted")
	}
	files[statsPath] = good
	if err := check(context.Background(), dir); err != nil {
		t.Fatalf("damaged file was kept: %v", err)
	}
}

func TestLoadFileLimitsUnpackedSize(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.gz")
	os.WriteFile(path, []byte(zip(strings.Repeat("remarks: x\n", 10000))), 0o644)
	set(t, &maxUnpacked, 1000)
	if _, err := loadFile(path, true, parseOrgs); err == nil || !strings.Contains(err.Error(), "too large") {
		t.Fatalf("got %v", err)
	}
}

func TestParseStatsNumbers(t *testing.T) {
	for rec, want := range map[string]int{
		"65535|1|":      1,
		"65535|2|":      1, // reaches into the 32-bit range
		"65536|5|":      0,
		"1|4294967295|": 65535,
		"4294967295|1|": 0,
		"0|1|":          -1,
		"1|0|":          -1,
		"-1|5|":         -1,
		"5|-1|":         -1,
		"4294967295|2|": -1,
		"4294967296|1|": -1,
		"1|4294967296|": -1,
		"9223372036854775807|9223372036854775807|":  -1,
		"18446744073709551615|1|":                   -1,
		"99999999999999999999999|1|":                -1,
		"1|99999999999999999999999999999999999999|": -1,
	} {
		snap, err := parseStats(strings.NewReader(header + "ripencc|*|asn|*|1|summary\nripencc||asn|" + rec + "|available\n"))
		if want < 0 && err == nil || want >= 0 && (err != nil || len(snap.Records) != want) {
			t.Errorf("%s: got %d records, %v", rec, len(snap.Records), err)
		}
	}
	for name, body := range map[string]string{
		"summary overflow": "ripencc|*|asn|*|18446744073709551617|summary\nripencc||asn|1|1||available\n",
		"summary negative": "ripencc|*|asn|*|-1|summary\nripencc||asn|1|1||available\n",
		"placeholder date": "",
		"unknown status":   "ripencc|*|asn|*|1|summary\nripencc||asn|1|1||surprise\n",
		"duplicate":        "ripencc|*|asn|*|2|summary\nripencc||asn|1|2||available\nripencc||asn|2|1||reserved\n",
	} {
		head := header
		if body == "" {
			head = strings.Replace(header, "20261221", "00010101", 1)
			body = "ripencc|*|asn|*|1|summary\nripencc||asn|1|1||available\n"
		}
		if _, err := parseStats(strings.NewReader(head + body)); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

func transferDoc(ranges string) string {
	return `{"transfers":[{"transfer_date":"2026-01-02T19:00:00Z","asns":{"transfer_set":[` + ranges + `]}}]}`
}

func TestParseTransfersNumbers(t *testing.T) {
	for in, want := range map[string]int{
		`{"start":65535,"end":65535}`:               1,
		`{"start":65535,"end":4294967295}`:          1,
		`{"start":65536,"end":4294967295}`:          0,
		`{"start":-9223372036854775808,"end":1}`:    -1,
		`{"start":0,"end":1}`:                       -1,
		`{"start":5,"end":4}`:                       -1,
		`{}`:                                        -1,
		`{"start":1,"end":4294967296}`:              -1,
		`{"start":1,"end":99999999999999999999999}`: -1,
		`{"start":1.5,"end":2}`:                     -1,
		`{"start":"1","end":2}`:                     -1,
	} {
		ev, err := parseTransfers(strings.NewReader(transferDoc(in)))
		if want < 0 && err == nil || want >= 0 && (err != nil || len(ev) != want) {
			t.Errorf("%s: got %d events, %v", in, len(ev), err)
		}
	}
	all := strings.TrimSuffix(strings.Repeat(`{"start":1,"end":65535},`, 20), ",")
	if _, err := parseTransfers(strings.NewReader(transferDoc(all))); err == nil {
		t.Error("too many transfers accepted")
	}
	if _, err := parseTransfers(strings.NewReader(transferDoc(`{"start":1,"end":1}`) + "x")); err == nil {
		t.Error("trailing data accepted")
	}
	if _, err := parseTransfers(strings.NewReader(strings.Replace(transferDoc(`{"start":1,"end":1}`), "2026", "0001", 1))); err == nil {
		t.Error("placeholder date accepted")
	}
}

func TestParseAutnumsNumbers(t *testing.T) {
	got, err := parseAutnums(strings.NewReader("aut-num: AS-5\n\naut-num: AS65536\n\naut-num: AS99999999999999999999\n\naut-num: AS\n\naut-num: AS65535\n"))
	if _, ok := got[65535]; err != nil || len(got) != 1 || !ok {
		t.Fatalf("got %v, %v", got, err)
	}
}

func TestTextIsSanitized(t *testing.T) {
	for in, want := range map[string]string{
		"Plain Name Ltd.":                "Plain Name Ltd.",
		"M\u00fcller & S\u00f6hne":       "M\u00fcller & S\u00f6hne",
		"a\x1b[31m\x00\r\nb\x7f":         "a[31mb",
		"a\u202eb\u200bc\u2028d\ufeff":   "abcd",
		"\xff\xfebad":                    "bad",
		"  x  ":                          "x",
		strings.Repeat("\u00fc", 100000): strings.Repeat("\u00fc", maxText),
	} {
		if got := clean(in); got != want {
			t.Errorf("clean(%.20q) = %.40q", in, got)
		}
	}
	for in, want := range map[string]string{"DE": "DE", "de": "", "D1": "", "": "", "DEU": "", "<b": ""} {
		if got := country(in); got != want {
			t.Errorf("country(%q) = %q", in, got)
		}
	}
	for in, want := range map[string]string{"org-a1-ripe": "ORG-A1-RIPE", "ORG-<b>": "", "": "", "ORG-" + strings.Repeat("A", 99): ""} {
		if got := org(in); got != want {
			t.Errorf("org(%.20q) = %q", in, got)
		}
	}
}

func TestOutputCannotInjectHTML(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x")
	if err := writeJSON(path, Holder{Name: "</script><img src=x>&"}); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(path); bytes.ContainsAny(b, "<>&") {
		t.Fatalf("got %s", b)
	}
}

func TestIncompleteDatabaseIsRejected(t *testing.T) {
	files := goodFiles()
	files[orgPath] = zip("organisation: ORG-OTHER-RIPE\norg-name: Other\n")
	serveFiles(t, files)
	if err := check(context.Background(), t.TempDir()); err == nil || !strings.Contains(err.Error(), "incomplete") {
		t.Fatalf("got %v", err)
	}
}

func TestPlausible(t *testing.T) {
	set(t, &now, func() time.Time { return time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC) })
	snap := func(date string, held, free int) Snapshot {
		s := Snapshot{Date: date, Records: map[int]Record{}}
		for i := 1; i <= held+free; i++ {
			s.Records[i] = Record{Status: "available"}
			if i <= held {
				s.Records[i] = Record{Status: "allocated", Holder: &Holder{Org: "A"}}
			}
		}
		return s
	}
	var st State
	diff(&st, snap("2026-05-30", 1500, 500))
	for _, c := range []struct {
		name string
		snap Snapshot
		ok   bool
	}{
		{"same", snap("2026-05-31", 1500, 500), true},
		{"at the limit", snap("2026-05-31", 1300, 700), true},
		{"tomorrow", snap("2026-06-02", 1500, 500), true},
		{"older", snap("2026-05-29", 1500, 500), false},
		{"future", snap("9999-12-31", 1500, 500), false},
		{"list shrinks", snap("2026-05-31", 1500, 299), false},
		{"list grows", snap("2026-05-31", 1500, 701), false},
		{"many freed", snap("2026-05-31", 1299, 701), false},
		{"many assigned", snap("2026-05-31", 1701, 299), false},
	} {
		if err := plausible(st, c.snap); (err == nil) != c.ok {
			t.Errorf("%s: got %v", c.name, err)
		}
	}
	if err := plausible(State{}, snap("9999-12-31", 1, 1)); err == nil {
		t.Error("first snapshot from the future accepted")
	}
}

func TestDamagedDataFilesAreRejected(t *testing.T) {
	snap := Snapshot{Date: "2026-01-02", Records: map[int]Record{1: {Status: "available"}}}
	for _, c := range []struct{ file, body string }{
		{"state.json", `null`},
		{"state.json", `{}`},
		{"state.json", `{"date":"x","asns":{"1":{"status":"available"}}}`},
		{"state.json", `{"date":"2026-01-01","asns":{"0":{"status":"available"}}}`},
		{"state.json", `{"date":"2026-01-01","asns":{"65536":{"status":"available"}}}`},
		{"state.json", `{"date":"2026-01-01","asns":{"1":{"status":"x"}}}`},
		{"state.json", `{"date":"2026-01-01","asns":{"1":{"status":"allocated"}}}`},
		{"events.json", `[{"asn":0,"date":"2026-01-01","type":"freed"}]`},
		{"events.json", `[{"asn":65536,"date":"2026-01-01","type":"freed"}]`},
		{"events.json", `[{"asn":1,"date":"x","type":"freed"}]`},
		{"events.json", `[{"asn":1,"date":"2026-01-01","type":"transferred"}]`},
	} {
		dir := t.TempDir()
		path := filepath.Join(dir, c.file)
		os.WriteFile(path, []byte(c.body), 0o644)
		if err := update(dir, snap, nil); err == nil {
			t.Errorf("%s: accepted %s", c.file, c.body)
		}
		if b, _ := os.ReadFile(path); string(b) != c.body {
			t.Errorf("%s was overwritten", c.file)
		}
	}
}

func FuzzParseStats(f *testing.F) {
	f.Add(goodFiles()[statsPath])
	f.Add(header + "ripencc|*|asn|*|1|summary\nripencc||asn|4294967295|4294967295||available\n")
	f.Fuzz(func(t *testing.T, in string) {
		snap, err := parseStats(strings.NewReader(in))
		if err != nil {
			return
		}
		for asn, r := range snap.Records {
			if asn < 1 || asn > maxASN || !validStatus(r.Status) || r.held() != (r.Holder != nil) {
				t.Fatalf("AS%d: %+v", asn, r)
			}
		}
	})
}

func FuzzParseTransfers(f *testing.F) {
	f.Add(goodFiles()[transfersPath])
	f.Add(transferDoc(`{"start":-1,"end":4294967296}`))
	f.Fuzz(func(t *testing.T, in string) {
		events, err := parseTransfers(strings.NewReader(in))
		if err != nil {
			return
		}
		for _, e := range events {
			if e.ASN < 1 || e.ASN > maxASN || e.From == nil || e.To == nil || day(e.Date).IsZero() {
				t.Fatalf("%+v", e)
			}
		}
	})
}

func FuzzParseDatabase(f *testing.F) {
	f.Add("aut-num: AS10\nas-name: TEN\norg: ORG-A-RIPE\n\norganisation: ORG-A-RIPE\norg-name: M\xfcller\n")
	f.Fuzz(func(t *testing.T, in string) {
		autnums, _ := parseAutnums(strings.NewReader(in))
		for asn, a := range autnums {
			if asn < 0 || asn > maxASN || a.name != clean(a.name) || a.org != org(a.org) {
				t.Fatalf("AS%d: %+v", asn, a)
			}
		}
		orgs, _ := parseOrgs(strings.NewReader(in))
		for h, name := range orgs {
			if h != org(h) || name != clean(name) {
				t.Fatalf("%q: %q", h, name)
			}
		}
	})
}
