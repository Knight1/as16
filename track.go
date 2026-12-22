package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"time"
)

// Event types.
const (
	Freed         = "freed"          // returned by its holder
	Available     = "available"      // reserved before, can now be assigned
	Withdrawn     = "withdrawn"      // available before, now reserved
	Assigned      = "assigned"       // given out, previous holder not known
	Reassigned    = "reassigned"     // given out, previous holder known
	HolderChanged = "holder_changed" // new organisation, no logged transfer
	Transferred   = "transferred"    // listed in the RIPE NCC transfer log
	EnteredRegion = "entered_region"
	LeftRegion    = "left_region"
)

// Event is one change of an AS number. Date is the day of the snapshot that
// first showed the change, or the logged day for transfers.
type Event struct {
	ASN     int     `json:"asn"`
	Date    string  `json:"date"`
	Type    string  `json:"type"`
	Status  string  `json:"status,omitempty"` // registry status after the change
	From    *Holder `json:"from,omitempty"`
	To      *Holder `json:"to,omitempty"`
	Reason  string  `json:"reason,omitempty"`
	FromRIR string  `json:"from_rir,omitempty"`
	ToRIR   string  `json:"to_rir,omitempty"`
}

// Entry is what we remember about one AS number between checks.
type Entry struct {
	Status     string  `json:"status"`
	Registered string  `json:"registered,omitempty"`
	Holder     *Holder `json:"holder,omitempty"`    // current holder
	Previous   *Holder `json:"previous,omitempty"`  // last holder if free
	FreedOn    string  `json:"freed_on,omitempty"`  // when it lost its holder
	StatusOn   string  `json:"status_on,omitempty"` // when Status was first seen
}

func (e Entry) held() bool { return Record{Status: e.Status}.held() }

// State is the content of state.json.
type State struct {
	Date string        `json:"date"`
	ASNs map[int]Entry `json:"asns"`
}

// FreeASN is one row of free.json.
type FreeASN struct {
	ASN int `json:"asn"`
	Entry
}

// diff applies snap to st and returns the resulting events. An empty state is
// filled silently, since nothing is known about earlier changes.
func diff(st *State, snap Snapshot) []Event {
	baseline := len(st.ASNs) == 0
	next := make(map[int]Entry, len(snap.Records))
	var events []Event

	for asn, rec := range snap.Records {
		old, known := st.ASNs[asn]
		cur := Entry{
			Status: rec.Status, Registered: rec.Registered, Holder: rec.Holder,
			Previous: old.Previous, FreedOn: old.FreedOn, StatusOn: old.StatusOn,
		}
		if !baseline && old.Status != rec.Status {
			cur.StatusOn = snap.Date
		}
		ev := Event{ASN: asn, Date: snap.Date, Status: rec.Status}

		switch {
		case baseline:
		case !known:
			ev.Type, ev.To = EnteredRegion, rec.Holder
		case old.held() && !rec.held():
			ev.Type, ev.From = Freed, old.Holder
			cur.Previous, cur.FreedOn = old.Holder, snap.Date
		case !old.held() && rec.held():
			ev.Type, ev.From, ev.To = Assigned, old.Previous, rec.Holder
			if old.Previous != nil {
				ev.Type = Reassigned
			}
		case !rec.held() && old.Status != rec.Status:
			ev.Type, ev.From = Withdrawn, old.Previous
			if rec.Status == "available" {
				ev.Type = Available
			}
		case rec.held() && rec.Holder.Org == "":
			// The database lags behind the stats file. Keep what we know.
			if old.Holder != nil {
				cur.Holder = old.Holder
			}
		case rec.held() && old.Holder != nil && old.Holder.Org != "" && old.Holder.Org != rec.Holder.Org:
			ev.Type, ev.From, ev.To = HolderChanged, old.Holder, rec.Holder
		}
		if ev.Type != "" {
			events = append(events, ev)
		}
		if rec.held() {
			cur.Previous, cur.FreedOn = nil, ""
		}
		next[asn] = cur
	}
	for asn, old := range st.ASNs {
		if _, ok := snap.Records[asn]; !ok {
			events = append(events, Event{ASN: asn, Date: snap.Date, Type: LeftRegion, From: old.Holder})
		}
	}
	st.Date, st.ASNs = snap.Date, next
	return events
}

// fillHolders completes the newest assignment event of each AS number when the
// holder only showed up in the database after the assignment.
func fillHolders(events []Event, st *State) {
	seen := map[int]bool{}
	for i := len(events) - 1; i >= 0; i-- {
		e := &events[i]
		if seen[e.ASN] || e.Type == Transferred {
			continue
		}
		seen[e.ASN] = true
		cur := st.ASNs[e.ASN]
		if e.To != nil && e.To.Org == "" && cur.held() && cur.Holder != nil && cur.Holder.Org != "" {
			e.To = cur.Holder
		}
	}
}

// mergeEvents adds new events to the history, sorted by date and AS number.
// Repeated events are dropped, as are observed changes that the transfer log
// already explains.
func mergeEvents(history, found, transfers []Event) []Event {
	const window = 14 * 24 * time.Hour
	moved := map[int][]time.Time{}
	for _, t := range transfers {
		moved[t.ASN] = append(moved[t.ASN], day(t.Date))
	}
	type key struct {
		asn        int
		date, kind string
		from, to   string
	}
	seen := map[key]bool{}
	var out []Event
	add := func(e Event) {
		k := key{asn: e.ASN, date: e.Date, kind: e.Type}
		if e.Type == Transferred {
			// One AS number can move more than once on the same day.
			k.from, k.to = e.From.Name, e.To.Name
		}
		if !seen[k] {
			seen[k] = true
			out = append(out, e)
		}
	}
	for _, e := range transfers {
		add(e)
	}
	for _, e := range slices.Concat(history, found) {
		switch e.Type {
		case Transferred:
			continue // the log is complete and was added above
		case HolderChanged, EnteredRegion, LeftRegion:
			if slices.ContainsFunc(moved[e.ASN], func(t time.Time) bool {
				return day(e.Date).Sub(t).Abs() <= window
			}) {
				continue
			}
		}
		add(e)
	}
	slices.SortStableFunc(out, func(a, b Event) int {
		if a.Date != b.Date {
			if a.Date < b.Date {
				return -1
			}
			return 1
		}
		return a.ASN - b.ASN
	})
	return out
}

func day(s string) time.Time {
	t, _ := time.Parse(time.DateOnly, s)
	return t
}

// update brings the files in dir up to date with snap and the transfer log.
func update(dir string, snap Snapshot, transfers []Event) error {
	statePath := filepath.Join(dir, "state.json")
	eventsPath := filepath.Join(dir, "events.json")

	var st State
	if err := readJSON(statePath, &st); err != nil {
		return err
	}
	var history []Event
	if err := readJSON(eventsPath, &history); err != nil {
		return err
	}
	if snap.Date < st.Date {
		return fmt.Errorf("snapshot %s is older than state %s", snap.Date, st.Date)
	}

	found := diff(&st, snap)
	for _, e := range found {
		log.Printf("%s AS%d %s: %s -> %s", e.Date, e.ASN, e.Type, label(e.From), label(e.To))
	}
	events := mergeEvents(history, found, transfers)
	fillHolders(events, &st)

	free := []FreeASN{}
	available := 0
	for _, asn := range slices.Sorted(maps.Keys(st.ASNs)) {
		if e := st.ASNs[asn]; !e.held() {
			free = append(free, FreeASN{asn, e})
			if e.Status == "available" {
				available++
			}
		}
	}

	// State goes last: if a write fails, the next run finds the same events
	// again and mergeEvents removes the duplicates.
	if err := writeJSON(eventsPath, events); err != nil {
		return err
	}
	if err := writeJSON(filepath.Join(dir, "free.json"), struct {
		Date string    `json:"date"`
		ASNs []FreeASN `json:"asns"`
	}{snap.Date, free}); err != nil {
		return err
	}
	if err := writeJSON(statePath, st); err != nil {
		return err
	}
	log.Printf("snapshot %s: %d available, %d reserved, %d new changes, %d events in total",
		snap.Date, available, len(free)-available, len(found), len(events))
	return nil
}

func label(h *Holder) string {
	if h == nil || h.Name == "" {
		return "-"
	}
	return fmt.Sprintf("%+q", h.Name)
}

// readJSON leaves v untouched if the file does not exist yet.
func readJSON(path string, v any) error {
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := json.Unmarshal(b, v); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return nil
}

// writeJSON writes pure ASCII JSON and replaces the file atomically.
func writeJSON(path string, v any) error {
	b, err := json.MarshalIndent(v, "", " ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(escape(b), '\n'), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// escape replaces non-ASCII characters, which only occur inside JSON strings.
func escape(b []byte) []byte {
	var out bytes.Buffer
	for _, r := range string(b) {
		switch {
		case r < 0x80:
			out.WriteByte(byte(r))
		case r > 0xffff:
			r -= 0x10000
			fmt.Fprintf(&out, `\u%04x\u%04x`, 0xd800+(r>>10), 0xdc00+(r&0x3ff))
		default:
			fmt.Fprintf(&out, `\u%04x`, r)
		}
	}
	return out.Bytes()
}
