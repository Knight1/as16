package watcher

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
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
	OrgChanged    = "org_changed"    // same holder, other organisation record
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

type eventKey struct {
	asn        int
	date, kind string
	from, to   string
}

// key identifies an event across checks.
func (e Event) key() eventKey {
	k := eventKey{asn: e.ASN, date: e.Date, kind: e.Type}
	if e.Type == Transferred {
		// One AS number can move more than once on the same day.
		k.from, k.to = e.From.Name, e.To.Name
	}
	return k
}

// sameHolder reports whether a holder only switched between two of its own
// organisation records, for example after becoming an LIR.
func sameHolder(a, b *Holder) bool {
	return a != nil && b != nil && a.Name != "" &&
		strings.EqualFold(a.Name, b.Name) && a.Country == b.Country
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
	seen := map[eventKey]bool{}
	var out []Event
	add := func(e Event) {
		if !seen[e.key()] {
			seen[e.key()] = true
			out = append(out, e)
		}
	}
	for _, e := range transfers {
		add(e)
	}
	for _, e := range slices.Concat(history, found) {
		if e.Type == HolderChanged && sameHolder(e.From, e.To) {
			e.Type = OrgChanged
		}
		switch e.Type {
		case Transferred:
			continue // the log is complete and was added above
		case HolderChanged, OrgChanged, EnteredRegion, LeftRegion:
			if slices.ContainsFunc(moved[e.ASN], func(t time.Time) bool {
				return day(e.Date).Sub(t).Abs() <= window
			}) {
				continue
			}
		}
		add(e)
	}
	slices.SortStableFunc(out, func(a, b Event) int {
		return cmp.Or(cmp.Compare(a.Date, b.Date), cmp.Compare(a.ASN, b.ASN))
	})
	return out
}

func day(s string) time.Time {
	t, _ := time.Parse(time.DateOnly, s)
	return t
}

// plausible rejects snapshots that would cause a flood of false events or, with
// a date in the future, block all later snapshots.
func plausible(st State, snap Snapshot) error {
	if snap.Date < st.Date {
		return fmt.Errorf("snapshot %s is older than state %s", snap.Date, st.Date)
	}
	if day(snap.Date).After(now().Add(48 * time.Hour)) {
		return fmt.Errorf("snapshot date %s is in the future", snap.Date)
	}
	if len(st.ASNs) == 0 {
		return nil
	}
	before, after := 0, 0
	for _, e := range st.ASNs {
		if e.held() {
			before++
		}
	}
	for _, r := range snap.Records {
		if r.held() {
			after++
		}
	}
	// About 1000 of 25750 AS numbers change in a whole year.
	limit := max(100, len(st.ASNs)/10)
	if d := len(snap.Records) - len(st.ASNs); d > limit || d < -limit {
		return fmt.Errorf("implausible snapshot: %d AS numbers listed, %d before; if this is right, remove state.json", len(snap.Records), len(st.ASNs))
	}
	if d := after - before; d > limit || d < -limit {
		return fmt.Errorf("implausible snapshot: %d AS numbers held, %d before; if this is right, remove state.json", after, before)
	}
	return nil
}

// loadState returns an empty state if the file does not exist yet.
func loadState(path string) (State, error) {
	var st State
	if err := readJSON(path, &st); errors.Is(err, fs.ErrNotExist) {
		return State{}, nil
	} else if err != nil {
		return State{}, err
	}
	if day(st.Date).IsZero() || len(st.ASNs) == 0 {
		return State{}, fmt.Errorf("%s: no usable state", path)
	}
	for asn, e := range st.ASNs {
		if asn < 1 || asn > maxASN || !validStatus(e.Status) || e.held() && e.Holder == nil {
			return State{}, fmt.Errorf("%s: bad entry for AS%d", path, asn)
		}
	}
	return st, nil
}

// loadEvents returns no events if the file does not exist yet.
func loadEvents(path string) ([]Event, error) {
	var events []Event
	if err := readJSON(path, &events); errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	for i, e := range events {
		if e.ASN < 1 || e.ASN > maxASN || day(e.Date).IsZero() ||
			e.Type == Transferred && (e.From == nil || e.To == nil) {
			return nil, fmt.Errorf("%s: bad event number %d", path, i+1)
		}
	}
	return events, nil
}

// update brings the files in dir up to date with snap and the transfer log.
func update(dir string, snap Snapshot, transfers []Event) error {
	statePath := filepath.Join(dir, "state.json")
	eventsPath := filepath.Join(dir, "events.json")

	st, err := loadState(statePath)
	if err != nil {
		return err
	}
	history, err := loadEvents(eventsPath)
	if err != nil {
		return err
	}
	if err := plausible(st, snap); err != nil {
		return err
	}

	found := diff(&st, snap)
	events := mergeEvents(history, found, transfers)
	fillHolders(events, &st)

	old := map[eventKey]bool{}
	for _, e := range history {
		old[e.key()] = true
	}
	added := 0
	for _, e := range events {
		if old[e.key()] {
			continue
		}
		added++
		if len(history) > 0 { // the first run imports thousands of transfers
			log.Printf("%s AS%d %s: %s -> %s", e.Date, e.ASN, e.Type, label(e.From), label(e.To))
		}
	}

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
	log.Printf("snapshot %s: %d available, %d reserved, %d new events, %d events in total",
		snap.Date, available, len(free)-available, added, len(events))
	return nil
}

func label(h *Holder) string {
	if h == nil || h.Name == "" {
		return "-"
	}
	if h.Org == "" {
		return fmt.Sprintf("%+q", h.Name)
	}
	return fmt.Sprintf("%+q (%s)", h.Name, h.Org)
}

func readJSON(path string, v any) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(b, v); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return nil
}

// writeJSON writes pure ASCII JSON and replaces the file atomically. The
// encoder also escapes <, > and &, so names cannot inject HTML.
func writeJSON(path string, v any) error {
	b, err := json.MarshalIndent(v, "", " ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	f, err := os.Create(tmp)
	if err != nil {
		return err
	}
	_, err = f.Write(append(escape(b), '\n'))
	// Without the sync a power loss could leave an empty file after the rename.
	err = errors.Join(err, f.Sync(), f.Close())
	if err == nil {
		err = os.Rename(tmp, path)
	}
	if err != nil {
		os.Remove(tmp)
	}
	return err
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
