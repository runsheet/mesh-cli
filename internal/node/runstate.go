package node

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// RunState is what a running node leaves beside its config for the
// other commands on the machine: its pid (`mesh node drain` signals it),
// once it drains a marker, and when its capacity is a range the
// capacity in force (`mesh node status` shows both). All live only as
// long as the process — but for an item's last handed-back session
// (RecordLastSession), which its next claim reads.
type RunState struct {
	// Dir is where the files live: ~/.mesh.
	Dir string
}

// DefaultRunState is the run state under ~/.mesh.
func DefaultRunState() (RunState, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return RunState{}, err
	}
	return RunState{Dir: filepath.Join(home, ".mesh")}, nil
}

// PIDPath is the pidfile: node.pid.
func (s RunState) PIDPath() string { return filepath.Join(s.Dir, "node.pid") }

// DrainingPath is the draining marker: node.draining.
func (s RunState) DrainingPath() string { return filepath.Join(s.Dir, "node.draining") }

// ScalingPath is a ranged node's capacity in force: node.scaling.
func (s RunState) ScalingPath() string { return filepath.Join(s.Dir, "node.scaling") }

// Started records pid as the running node, clearing a marker a node
// that died draining left behind.
func (s RunState) Started(pid int) error {
	if err := os.MkdirAll(s.Dir, 0o700); err != nil {
		return err
	}
	_ = os.Remove(s.DrainingPath())
	_ = os.Remove(s.ScalingPath())
	return os.WriteFile(s.PIDPath(), []byte(strconv.Itoa(pid)+"\n"), 0o600)
}

// MarkDraining leaves the marker that says the node is draining.
func (s RunState) MarkDraining() error {
	return os.WriteFile(s.DrainingPath(), []byte(strconv.Itoa(os.Getpid())+"\n"), 0o600)
}

// Stopped removes the pidfile and the marker, as the node exits — the
// pidfile only if it is still pid's, so a node started after this one
// keeps its own.
func (s RunState) Stopped(pid int) {
	if got, err := s.PID(); err == nil && got == pid {
		_ = os.Remove(s.PIDPath())
	}
	_ = os.Remove(s.DrainingPath())
	_ = os.Remove(s.ScalingPath())
	_ = os.Remove(s.SharesPath())
	_ = os.Remove(s.StandingPath())
	_ = os.Remove(s.FindingsPath())
}

// SharesPath is each served org's floor, held and ready as of the last
// pass: node.shares (ADR-023, Reporting).
func (s RunState) SharesPath() string { return filepath.Join(s.Dir, "node.shares") }

// StandingPath is each scheduled account's clock standing as of the
// last tick: node.standing (goal
// every-subscription-lands-full-at-its-reset, item 6).
func (s RunState) StandingPath() string { return filepath.Join(s.Dir, "node.standing") }

// WriteStanding leaves each scheduled account's clock standing for
// `mesh node status`, atomic like WriteScaling; an empty list removes
// the file.
func (s RunState) WriteStanding(rows []AccountStanding) error {
	if len(rows) == 0 {
		if err := os.Remove(s.StandingPath()); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	data, err := json.Marshal(rows)
	if err != nil {
		return err
	}
	tmp := s.StandingPath() + ".tmp"
	if err := os.WriteFile(tmp, append(data, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.StandingPath())
}

// Standing reads what WriteStanding left; false when nothing is there
// or it cannot be read.
func (s RunState) Standing() ([]AccountStanding, bool) {
	data, err := os.ReadFile(s.StandingPath())
	if err != nil {
		return nil, false
	}
	var rows []AccountStanding
	if json.Unmarshal(data, &rows) != nil {
		return nil, false
	}
	return rows, true
}

// FindingsPath is the quartermaster's last run's findings as of the
// last tick: node.findings (goal the-quartermaster-keeps-the-nodes-fit).
func (s RunState) FindingsPath() string { return filepath.Join(s.Dir, "node.findings") }

// WriteFindings leaves the quartermaster's last findings for `mesh node
// status`, atomic like WriteStanding; an empty list removes the file.
func (s RunState) WriteFindings(findings []Finding) error {
	if len(findings) == 0 {
		if err := os.Remove(s.FindingsPath()); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	data, err := json.Marshal(findings)
	if err != nil {
		return err
	}
	tmp := s.FindingsPath() + ".tmp"
	if err := os.WriteFile(tmp, append(data, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.FindingsPath())
}

// Findings reads what WriteFindings left; false when nothing is there
// or it cannot be read.
func (s RunState) Findings() ([]Finding, bool) {
	data, err := os.ReadFile(s.FindingsPath())
	if err != nil {
		return nil, false
	}
	var findings []Finding
	if json.Unmarshal(data, &findings) != nil {
		return nil, false
	}
	return findings, true
}

// ErrNoNode is PID's answer when no pidfile is there.
var ErrNoNode = errors.New("no node is running on this machine (no pidfile)")

// PID reads the pidfile.
func (s RunState) PID() (int, error) {
	data, err := os.ReadFile(s.PIDPath())
	if errors.Is(err, os.ErrNotExist) {
		return 0, ErrNoNode
	}
	if err != nil {
		return 0, err
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid <= 0 {
		return 0, fmt.Errorf("%s holds no pid: %q", s.PIDPath(), strings.TrimSpace(string(data)))
	}
	return pid, nil
}

// Draining reports whether the marker is there.
func (s RunState) Draining() bool {
	_, err := os.Stat(s.DrainingPath())
	return err == nil
}

// LastSessionPath is where an item's last handed-back build session
// left what it spent its budget on: items/<item id>.last-session.
func (s RunState) LastSessionPath(itemID string) string {
	return filepath.Join(s.Dir, "items", url.PathEscape(itemID)+".last-session")
}

// RecordLastSession keeps what a handed-back build of the item spent its
// budget on (harness.Result.SpentOn, ADR 012 Hand-back), for the item's
// next claim on this node to name in its prompt. It outlives the
// process: the next attempt may come after a restart.
func (s *RunState) RecordLastSession(itemID, spentOn string) error {
	if s == nil || itemID == "" {
		return nil
	}
	p := s.LastSessionPath(itemID)
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, []byte(strings.TrimSpace(spentOn)+"\n"), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, p)
}

// LastSession is what RecordLastSession kept for the item; "" when
// nothing was (or s is nil).
func (s *RunState) LastSession(itemID string) string {
	if s == nil || itemID == "" {
		return ""
	}
	data, err := os.ReadFile(s.LastSessionPath(itemID))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

// ClearLastSession forgets the item's record: a build that ran to its
// end without a hand-back has nothing left to warn the next one of.
func (s *RunState) ClearLastSession(itemID string) {
	if s == nil || itemID == "" {
		return
	}
	_ = os.Remove(s.LastSessionPath(itemID))
}

// AttestationsPath is the node's attestation outcomes of the last hour:
// node.attestations (goal the-node-attests-the-head-it-pushed, item 8).
// It outlives the process, so a node restarted inside the hour counts
// on from it.
func (s RunState) AttestationsPath() string { return filepath.Join(s.Dir, "node.attestations") }

// AttestationOutcome is one upload's end: recorded by the platform, or
// refused with its words (never an unsupported or failed upload).
type AttestationOutcome struct {
	At      time.Time `json:"at"`
	Refused bool      `json:"refused,omitempty"`
}

// AttestationWindow is how far back the counts reach: the trailing hour.
const AttestationWindow = time.Hour

// WriteAttestations leaves the outcomes for `mesh node status`, atomic
// like WriteScaling.
func (s RunState) WriteAttestations(rows []AttestationOutcome) error {
	if rows == nil {
		rows = []AttestationOutcome{}
	}
	if err := os.MkdirAll(s.Dir, 0o700); err != nil {
		return err
	}
	data, err := json.Marshal(rows)
	if err != nil {
		return err
	}
	tmp := s.AttestationsPath() + ".tmp"
	if err := os.WriteFile(tmp, append(data, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.AttestationsPath())
}

// Attestations reads what WriteAttestations left; false when nothing is
// there or it cannot be read.
func (s RunState) Attestations() ([]AttestationOutcome, bool) {
	data, err := os.ReadFile(s.AttestationsPath())
	if err != nil {
		return nil, false
	}
	var rows []AttestationOutcome
	if json.Unmarshal(data, &rows) != nil {
		return nil, false
	}
	return rows, true
}

// CountAttestations is how many of rows were recorded and refused in
// the hour before now.
func CountAttestations(rows []AttestationOutcome, now time.Time) (recorded, refused int) {
	for _, r := range rows {
		if now.Sub(r.At) > AttestationWindow || r.At.After(now) {
			continue
		}
		if r.Refused {
			refused++
		} else {
			recorded++
		}
	}
	return recorded, refused
}

// AttestationCounts counts the node's `attestation recorded` and
// `attestation refused` outcomes over the trailing hour, shared by every
// session's validator (ValidationNotices.Counts) and read by the loop's
// health line. With State set each outcome is left at node.attestations
// for `mesh node status`, and the first use reads back what a previous
// process left. A nil *AttestationCounts counts nothing.
type AttestationCounts struct {
	State *RunState
	// Now is the clock (time.Now when nil).
	Now func() time.Time

	mu     sync.Mutex
	loaded bool
	rows   []AttestationOutcome
}

func (c *AttestationCounts) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

// load reads back the state file once, under c.mu.
func (c *AttestationCounts) load() {
	if c.loaded {
		return
	}
	c.loaded = true
	if c.State != nil {
		if rows, ok := c.State.Attestations(); ok {
			c.rows = append(rows, c.rows...)
		}
	}
}

// Note counts one outcome now: recorded, or refused.
func (c *AttestationCounts) Note(refused bool) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.load()
	now := c.now()
	kept := c.rows[:0]
	for _, r := range c.rows {
		if now.Sub(r.At) <= AttestationWindow {
			kept = append(kept, r)
		}
	}
	c.rows = append(kept, AttestationOutcome{At: now, Refused: refused})
	if c.State != nil {
		_ = c.State.WriteAttestations(c.rows)
	}
}

// Hour is the recorded and refused counts of the hour before now.
func (c *AttestationCounts) Hour() (recorded, refused int) {
	if c == nil {
		return 0, 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.load()
	return CountAttestations(c.rows, c.now())
}

// HealthLine is the health line's attestation part:
// `attestations recorded <n> refused <m> (1h)`.
func (c *AttestationCounts) HealthLine() string {
	rec, ref := c.Hour()
	return fmt.Sprintf("attestations recorded %d refused %d (1h)", rec, ref)
}

// CachePath is the shared tree cache's hit and miss counts: node.cache
// (SharedCache). Unlike node.scaling it outlives the process, so the
// counts run on across restarts for `mesh node status`'s hit rate.
func (s RunState) CachePath() string { return filepath.Join(s.Dir, "node.cache") }

// CacheCounts is the shared tree cache's hits and misses since the
// counts began, blobs and trees apart.
type CacheCounts struct {
	BlobHits   int64 `json:"blobHits"`
	BlobMisses int64 `json:"blobMisses"`
	TreeHits   int64 `json:"treeHits"`
	TreeMisses int64 `json:"treeMisses"`
}

// WriteCacheCounts leaves the counts for `mesh node status`, atomic
// like WriteScaling, each write through its own temporary file so two
// writers never rename one another's.
func (s RunState) WriteCacheCounts(c CacheCounts) error {
	if err := os.MkdirAll(s.Dir, 0o700); err != nil {
		return err
	}
	data, err := json.Marshal(c)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(s.Dir, filepath.Base(s.CachePath())+".*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	_, err = f.Write(append(data, '\n'))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Chmod(tmp, 0o600)
	}
	if err == nil {
		err = os.Rename(tmp, s.CachePath())
	}
	if err != nil {
		os.Remove(tmp)
	}
	return err
}

// CacheCounts reads what WriteCacheCounts left; false when nothing is
// there or it cannot be read.
func (s RunState) CacheCounts() (CacheCounts, bool) {
	data, err := os.ReadFile(s.CachePath())
	if err != nil {
		return CacheCounts{}, false
	}
	var c CacheCounts
	if json.Unmarshal(data, &c) != nil {
		return CacheCounts{}, false
	}
	return c, true
}

// TrailerCountsPath is the day's count of commits the push tool stripped
// a Claude Co-Authored-By trailer from (nodetools.Push's
// OnTrailerStripped): node.trailers, outliving the process like
// node.cache, so `mesh node status` reads it.
func (s RunState) TrailerCountsPath() string { return filepath.Join(s.Dir, "node.trailers") }

// TrailerCounts is how many commits had the trailer stripped on Day
// (UTC, 2006-01-02).
type TrailerCounts struct {
	Day      string `json:"day"`
	Stripped int    `json:"stripped"`
}

// WriteTrailerCounts leaves the counts for `mesh node status`, atomic
// like WriteCacheCounts.
func (s RunState) WriteTrailerCounts(c TrailerCounts) error {
	if err := os.MkdirAll(s.Dir, 0o700); err != nil {
		return err
	}
	data, err := json.Marshal(c)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(s.Dir, filepath.Base(s.TrailerCountsPath())+".*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	_, err = f.Write(append(data, '\n'))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Chmod(tmp, 0o600)
	}
	if err == nil {
		err = os.Rename(tmp, s.TrailerCountsPath())
	}
	if err != nil {
		os.Remove(tmp)
	}
	return err
}

// TrailerCounts reads what WriteTrailerCounts left; false when nothing
// is there or it cannot be read.
func (s RunState) TrailerCounts() (TrailerCounts, bool) {
	data, err := os.ReadFile(s.TrailerCountsPath())
	if err != nil {
		return TrailerCounts{}, false
	}
	var c TrailerCounts
	if json.Unmarshal(data, &c) != nil {
		return TrailerCounts{}, false
	}
	return c, true
}

var trailerCountsMu sync.Mutex

// NoteTrailerStripped adds n to now's day's count, starting the count
// afresh when the day left is an earlier one.
func (s RunState) NoteTrailerStripped(now time.Time, n int) error {
	trailerCountsMu.Lock()
	defer trailerCountsMu.Unlock()
	day := now.UTC().Format("2006-01-02")
	c, _ := s.TrailerCounts()
	if c.Day != day {
		c = TrailerCounts{Day: day}
	}
	c.Stripped += n
	return s.WriteTrailerCounts(c)
}

// TrailersToday is now's day's count, 0 when the count left is an
// earlier day's or there is none.
func (s RunState) TrailersToday(now time.Time) int {
	c, ok := s.TrailerCounts()
	if !ok || c.Day != now.UTC().Format("2006-01-02") {
		return 0
	}
	return c.Stripped
}

// CacheSizePath is the last measured size of the node's cache root and
// scratch root: node.cachesize (CacheTrim). Like node.cache it outlives
// the process, so `mesh node status` still has the last reading — with
// when it was taken — between the hourly measurements.
func (s RunState) CacheSizePath() string { return filepath.Join(s.Dir, "node.cachesize") }

// CacheReading is one measurement of the cache root (SharedCacheRoot,
// the Go build cache under it included) against its cap, and of the
// scratch root beside it.
type CacheReading struct {
	Root         string    `json:"root"`
	Bytes        int64     `json:"bytes"`
	Cap          int64     `json:"cap"`
	ScratchRoot  string    `json:"scratchRoot,omitempty"`
	ScratchBytes int64     `json:"scratchBytes"`
	At           time.Time `json:"at"`
}

// WriteCacheSize leaves the reading for `mesh node status`, atomic.
func (s RunState) WriteCacheSize(r CacheReading) error {
	if err := os.MkdirAll(s.Dir, 0o700); err != nil {
		return err
	}
	data, err := json.Marshal(r)
	if err != nil {
		return err
	}
	tmp := s.CacheSizePath() + ".tmp"
	if err := os.WriteFile(tmp, append(data, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.CacheSizePath())
}

// CacheSize reads what WriteCacheSize left; false when nothing is there
// or it cannot be read.
func (s RunState) CacheSize() (CacheReading, bool) {
	data, err := os.ReadFile(s.CacheSizePath())
	if err != nil {
		return CacheReading{}, false
	}
	var r CacheReading
	if json.Unmarshal(data, &r) != nil {
		return CacheReading{}, false
	}
	return r, true
}
