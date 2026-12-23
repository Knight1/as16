package watcher

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	maxASN       = 65535
	maxText      = 256       // characters kept of a name
	maxTransfers = 1_000_000 // transferred AS numbers, 7264 in December 2026
)

// maxUnpacked limits decompression. The largest dump unpacked to 79 MiB in
// December 2026.
var maxUnpacked int64 = 512 << 20

var orgHandle = regexp.MustCompile(`^ORG-[A-Z0-9-]{1,40}$`)

// Record is one 16-bit AS number as listed in the delegated-extended file.
type Record struct {
	Status     string // allocated, assigned, available or reserved
	Registered string // YYYY-MM-DD, empty if not held
	Holder     *Holder
}

func (r Record) held() bool { return r.Status == "allocated" || r.Status == "assigned" }

func validStatus(s string) bool {
	return slices.Contains([]string{"allocated", "assigned", "available", "reserved"}, s)
}

// Holder describes who holds an AS number.
type Holder struct {
	Org     string `json:"org,omitempty"` // RIPE Database organisation handle
	Name    string `json:"name,omitempty"`
	Country string `json:"country,omitempty"`
}

// Snapshot is the state of all 16-bit AS numbers on one day.
type Snapshot struct {
	Date    string
	Records map[int]Record
}

// loadFile parses a cached source file. A file that cannot be parsed is
// removed. Otherwise the server would keep answering "not modified" and the
// damaged copy would stay.
func loadFile[T any](path string, zipped bool, parse func(io.Reader) (T, error)) (T, error) {
	var zero T
	f, err := os.Open(path)
	if err != nil {
		return zero, err
	}
	var v T
	if zipped {
		var gz *gzip.Reader
		if gz, err = gzip.NewReader(f); err == nil {
			v, err = parse(http.MaxBytesReader(nil, gz, maxUnpacked))
		}
	} else {
		v, err = parse(f)
	}
	f.Close()
	if err != nil {
		os.Remove(path)
		return zero, fmt.Errorf("%s: %w", path, err)
	}
	return v, nil
}

// loadSnapshot combines the stats file with holder data from the database.
func loadSnapshot(files sourceFiles) (Snapshot, error) {
	snap, err := loadFile(files.stats, false, parseStats)
	if err != nil {
		return snap, err
	}
	autnums, err := loadFile(files.autnum, true, parseAutnums)
	if err != nil {
		return snap, err
	}
	orgs, err := loadFile(files.org, true, parseOrgs)
	if err != nil {
		return snap, err
	}
	held, named := 0, 0
	for asn, rec := range snap.Records {
		if !rec.held() {
			continue
		}
		held++
		if a, ok := autnums[asn]; ok {
			rec.Holder.Org = a.org
			rec.Holder.Name = orgs[a.org]
			if rec.Holder.Name != "" {
				named++
			}
			if rec.Holder.Name == "" {
				rec.Holder.Name = a.name
			}
		}
	}
	// Normally about 95% have an organisation.
	if named < held/2 || named == 0 {
		return snap, fmt.Errorf("database dumps incomplete: %d of %d holders found", named, held)
	}
	return snap, nil
}

// parseStats reads the delegated-extended format. The record count is checked
// against the summary line so that a damaged file cannot cause false events.
func parseStats(r io.Reader) (Snapshot, error) {
	snap := Snapshot{Records: map[int]Record{}}
	var want, got uint64
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		line := sc.Text()
		if strings.HasPrefix(line, "#") {
			continue
		}
		f := strings.Split(line, "|")
		if snap.Date == "" {
			// version|registry|serial|records|startdate|enddate|UTCoffset
			if len(f) < 7 || f[1] != "ripencc" || isoDate(f[5]) == "" {
				return snap, fmt.Errorf("bad header %.100q", line)
			}
			snap.Date = isoDate(f[5])
			continue
		}
		if len(f) < 6 || f[2] != "asn" {
			continue
		}
		if f[5] == "summary" {
			n, err := strconv.ParseUint(f[4], 10, 32)
			if err != nil {
				return snap, fmt.Errorf("bad summary %.100q", line)
			}
			want = n
			continue
		}
		got++
		if len(f) < 7 || !validStatus(f[6]) {
			return snap, fmt.Errorf("bad record %.100q", line)
		}
		// Both fit in 32 bits, so the 64-bit sum cannot overflow.
		start, err1 := strconv.ParseUint(f[3], 10, 32)
		count, err2 := strconv.ParseUint(f[4], 10, 32)
		if err1 != nil || err2 != nil || start == 0 || count == 0 || start+count-1 > math.MaxUint32 {
			return snap, fmt.Errorf("bad record %.100q", line)
		}
		for n := start; n < start+count && n <= maxASN; n++ {
			asn := int(n)
			if _, dup := snap.Records[asn]; dup {
				return snap, fmt.Errorf("AS%d is listed twice", asn)
			}
			rec := Record{Status: f[6]}
			if rec.held() {
				rec.Registered = isoDate(f[5])
				rec.Holder = &Holder{Country: country(f[1])}
			}
			snap.Records[asn] = rec
		}
	}
	if err := sc.Err(); err != nil {
		return snap, err
	}
	if want != got || got == 0 {
		return snap, fmt.Errorf("incomplete file: summary says %d asn records, found %d", want, got)
	}
	return snap, nil
}

// clean makes text from outside safe to show: it drops control and invisible
// formatting characters and limits the length.
func clean(s string) string {
	s = strings.Map(func(r rune) rune {
		if r == utf8.RuneError || unicode.In(r, unicode.C, unicode.Zl, unicode.Zp) {
			return -1
		}
		return r
	}, s)
	if r := []rune(s); len(r) > maxText {
		s = string(r[:maxText])
	}
	return strings.TrimSpace(s)
}

// country returns s if it looks like a country code, otherwise nothing.
func country(s string) string {
	if len(s) != 2 || s[0] < 'A' || s[0] > 'Z' || s[1] < 'A' || s[1] > 'Z' {
		return ""
	}
	return s
}

// org returns the handle in upper case, or nothing if it is malformed.
func org(s string) string {
	s = strings.ToUpper(s)
	if !orgHandle.MatchString(s) {
		return ""
	}
	return s
}

// isoDate returns nothing for invalid dates and placeholders like 00010101.
func isoDate(s string) string {
	t, err := time.Parse("20060102", s)
	if err != nil || t.Year() < 1970 {
		return ""
	}
	return t.Format(time.DateOnly)
}

type autnum struct{ name, org string }

func parseAutnums(r io.Reader) (map[int]autnum, error) {
	out := map[int]autnum{}
	err := eachObject(r, func(o map[string]string) {
		asn, err := strconv.ParseUint(strings.TrimPrefix(strings.ToUpper(o["aut-num"]), "AS"), 10, 16)
		if err == nil {
			out[int(asn)] = autnum{name: clean(o["as-name"]), org: org(o["org"])}
		}
	})
	return out, err
}

func parseOrgs(r io.Reader) (map[string]string, error) {
	out := map[string]string{}
	err := eachObject(r, func(o map[string]string) {
		if h := org(o["organisation"]); h != "" {
			out[h] = clean(o["org-name"])
		}
	})
	return out, err
}

// eachObject calls fn with the first value of each attribute we need, for
// every RPSL object. The dumps are Latin-1 encoded.
func eachObject(r io.Reader, fn func(map[string]string)) error {
	obj := map[string]string{}
	flush := func() {
		if len(obj) > 0 {
			fn(obj)
			obj = map[string]string{}
		}
	}
	sc := bufio.NewScanner(r)
	sc.Buffer(nil, 4<<20)
	for sc.Scan() {
		line := sc.Bytes()
		if len(line) == 0 {
			flush()
			continue
		}
		// Comments and continuation lines never match one of the names.
		name, val, _ := bytes.Cut(line, []byte(":"))
		switch key := string(name); key {
		case "aut-num", "as-name", "org", "organisation", "org-name":
			if _, seen := obj[key]; !seen {
				val, _, _ = bytes.Cut(val, []byte("#"))
				obj[key] = strings.TrimSpace(latin1(val))
			}
		}
	}
	flush()
	return sc.Err()
}

func latin1(b []byte) string {
	r := make([]rune, len(b))
	for i, c := range b {
		r[i] = rune(c)
	}
	return string(r)
}

// parseTransfers turns the RIPE NCC transfer log into events.
func parseTransfers(r io.Reader) ([]Event, error) {
	type party struct {
		Name    string `json:"name"`
		Country string `json:"country_code"`
	}
	var doc struct {
		Transfers []struct {
			Date string `json:"transfer_date"`
			Type string `json:"type"`
			ASNs struct {
				Set []struct{ Start, End uint32 } `json:"transfer_set"`
			} `json:"asns"`
			From    party  `json:"source_organization"`
			To      party  `json:"recipient_organization"`
			FromRIR string `json:"source_rir"`
			ToRIR   string `json:"recipient_rir"`
		} `json:"transfers"`
	}
	dec := json.NewDecoder(r)
	if err := dec.Decode(&doc); err != nil {
		return nil, err
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("unexpected data after the transfer log")
	}
	if len(doc.Transfers) == 0 {
		return nil, fmt.Errorf("transfer log is empty")
	}
	var out []Event
	for _, t := range doc.Transfers {
		if len(t.ASNs.Set) == 0 {
			continue
		}
		date, err := time.Parse(time.RFC3339, t.Date)
		if err != nil || date.Year() < 1970 {
			return nil, fmt.Errorf("bad transfer date %.100q", t.Date)
		}
		for _, s := range t.ASNs.Set {
			if s.Start == 0 || s.End < s.Start {
				return nil, fmt.Errorf("bad AS number range %d-%d", s.Start, s.End)
			}
			for asn := s.Start; asn <= s.End && asn <= maxASN; asn++ {
				if len(out) >= maxTransfers {
					return nil, errors.New("too many transfers")
				}
				e := Event{
					ASN: int(asn), Date: date.Format(time.DateOnly), Type: Transferred,
					From:   &Holder{Name: clean(t.From.Name), Country: country(t.From.Country)},
					To:     &Holder{Name: clean(t.To.Name), Country: country(t.To.Country)},
					Reason: strings.ToLower(clean(t.Type)),
				}
				if t.FromRIR != t.ToRIR {
					e.FromRIR, e.ToRIR = clean(t.FromRIR), clean(t.ToRIR)
				}
				out = append(out, e)
			}
		}
	}
	return out, nil
}
