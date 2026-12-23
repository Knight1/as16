package watcher

import (
	"bufio"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"
)

const maxASN = 65535

// Record is one 16-bit AS number as listed in the delegated-extended file.
type Record struct {
	Status     string // allocated, assigned, available or reserved
	Registered string // YYYY-MM-DD, empty if not held
	Holder     *Holder
}

func (r Record) held() bool { return r.Status == "allocated" || r.Status == "assigned" }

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

func loadFile[T any](path string, zipped bool, parse func(io.Reader) (T, error)) (T, error) {
	var zero T
	f, err := os.Open(path)
	if err != nil {
		return zero, err
	}
	defer f.Close()
	var r io.Reader = f
	if zipped {
		gz, err := gzip.NewReader(f)
		if err != nil {
			return zero, fmt.Errorf("%s: %w", path, err)
		}
		r = gz
	}
	v, err := parse(r)
	if err != nil {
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
	if len(autnums) == 0 || len(orgs) == 0 {
		return snap, fmt.Errorf("database dump contains no objects")
	}
	for asn, rec := range snap.Records {
		if a, ok := autnums[asn]; ok && rec.held() {
			rec.Holder.Org = a.org
			rec.Holder.Name = orgs[a.org]
			if rec.Holder.Name == "" {
				rec.Holder.Name = a.name
			}
		}
	}
	return snap, nil
}

// parseStats reads the delegated-extended format. The record count is checked
// against the summary line so that a damaged file cannot cause false events.
func parseStats(r io.Reader) (Snapshot, error) {
	snap := Snapshot{Records: map[int]Record{}}
	want, got := -1, 0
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
				return snap, fmt.Errorf("bad header %q", line)
			}
			snap.Date = isoDate(f[5])
			continue
		}
		if len(f) < 6 || f[2] != "asn" {
			continue
		}
		if f[5] == "summary" {
			n, err := strconv.Atoi(f[4])
			if err != nil {
				return snap, fmt.Errorf("bad summary %q", line)
			}
			want = n
			continue
		}
		got++
		if len(f) < 7 {
			return snap, fmt.Errorf("bad record %q", line)
		}
		start, err1 := strconv.Atoi(f[3])
		count, err2 := strconv.Atoi(f[4])
		if err1 != nil || err2 != nil {
			return snap, fmt.Errorf("bad record %q", line)
		}
		for asn := start; asn < start+count && asn <= maxASN; asn++ {
			rec := Record{Status: f[6]}
			if rec.held() {
				rec.Registered = isoDate(f[5])
				rec.Holder = &Holder{Country: f[1]}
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

func isoDate(s string) string {
	t, err := time.Parse("20060102", s)
	if err != nil {
		return ""
	}
	return t.Format(time.DateOnly)
}

type autnum struct{ name, org string }

func parseAutnums(r io.Reader) (map[int]autnum, error) {
	out := map[int]autnum{}
	err := eachObject(r, func(o map[string]string) {
		asn, err := strconv.Atoi(strings.TrimPrefix(strings.ToUpper(o["aut-num"]), "AS"))
		if err == nil && asn <= maxASN {
			out[asn] = autnum{name: o["as-name"], org: strings.ToUpper(o["org"])}
		}
	})
	return out, err
}

func parseOrgs(r io.Reader) (map[string]string, error) {
	out := map[string]string{}
	err := eachObject(r, func(o map[string]string) {
		if h := o["organisation"]; h != "" {
			out[strings.ToUpper(h)] = o["org-name"]
		}
	})
	return out, err
}

// eachObject calls fn with the first value of each attribute of every RPSL
// object. The dumps are Latin-1 encoded.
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
		if strings.IndexByte("#% \t+", line[0]) >= 0 {
			continue // comment or continuation line
		}
		key, val, ok := strings.Cut(latin1(line), ":")
		if !ok {
			continue
		}
		if _, seen := obj[key]; !seen {
			val, _, _ = strings.Cut(val, "#")
			obj[key] = strings.TrimSpace(val)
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
	type org struct {
		Name    string `json:"name"`
		Country string `json:"country_code"`
	}
	var doc struct {
		Transfers []struct {
			Date string `json:"transfer_date"`
			Type string `json:"type"`
			ASNs struct {
				Set []struct{ Start, End int } `json:"transfer_set"`
			} `json:"asns"`
			From    org    `json:"source_organization"`
			To      org    `json:"recipient_organization"`
			FromRIR string `json:"source_rir"`
			ToRIR   string `json:"recipient_rir"`
		} `json:"transfers"`
	}
	if err := json.NewDecoder(r).Decode(&doc); err != nil {
		return nil, err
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
		if err != nil {
			return nil, err
		}
		for _, s := range t.ASNs.Set {
			for asn := s.Start; asn <= s.End && asn <= maxASN; asn++ {
				e := Event{
					ASN: asn, Date: date.Format(time.DateOnly), Type: Transferred,
					From:   &Holder{Name: t.From.Name, Country: t.From.Country},
					To:     &Holder{Name: t.To.Name, Country: t.To.Country},
					Reason: strings.ToLower(t.Type),
				}
				if t.FromRIR != t.ToRIR {
					e.FromRIR, e.ToRIR = t.FromRIR, t.ToRIR
				}
				out = append(out, e)
			}
		}
	}
	return out, nil
}
