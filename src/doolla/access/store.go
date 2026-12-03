package access

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

var ErrConflict = errors.New("policy version conflict")

type Revision struct {
	Operation    string    `json:"operation"`
	Version      uint64    `json:"version"`
	Actor        string    `json:"actor"`
	PublishedAt  time.Time `json:"published_at"`
	RestoredFrom uint64    `json:"restored_from,omitempty"`
}

type storedRevision struct {
	Revision
	Policy Policy `json:"policy"`
}

// AuditRecord contains decision metadata only. Keep SQL, values, credentials
// and returned data outside the decision ledger. Reason is a short, stable code.
type AuditRecord struct {
	At        time.Time `json:"at"`
	Version   uint64    `json:"version"`
	RequestID string    `json:"request_id,omitempty"`
	Tenant    string    `json:"tenant,omitempty"`
	Subject   string    `json:"subject,omitempty"`
	Action    string    `json:"action"`
	Reason    string    `json:"reason,omitempty"`
	Tables    []string  `json:"tables,omitempty"`
	RuleIDs   []string  `json:"rule_ids,omitempty"`
	Allowed   bool      `json:"allowed"`
}

type Store struct {
	dir         string
	versionsDir fs.FileInfo
	checkedDir  fs.FileInfo
	empty       *Snapshot
	mu          sync.Mutex
	snapshot    *Snapshot
	history     []Revision
	auditMu     sync.Mutex
	lastAudit   uint64
}

// OpenStore opens a repository of immutable revisions in a private local
// directory. Multiple handles and processes can publish safely: a hard link
// installs a complete fsynced record at the next version only if absent.
// This requires a filesystem supporting atomic hard links within one directory.
func OpenStore(dir string) (*Store, error) {
	if dir == "" {
		return nil, errors.New("policy directory is required")
	}
	dir, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	for _, name := range []string{"versions", "audit"} {
		if err := os.MkdirAll(filepath.Join(dir, name), 0700); err != nil {
			return nil, err
		}
	}
	info, err := os.Stat(filepath.Join(dir, "versions"))
	if err != nil {
		return nil, err
	}
	empty, err := Compile(Policy{})
	if err != nil {
		return nil, err
	}
	s := &Store{dir: dir, empty: empty, snapshot: empty, versionsDir: info}
	if err := s.refresh(); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *Store) versionPath(v uint64) string {
	return filepath.Join(s.dir, "versions", fmt.Sprintf("%020d.json", v))
}
func (s *Store) auditPath(seq uint64) string {
	// Immutable files prevent a crash or concurrent process from interleaving
	// events. Buckets cap the number of entries per directory.
	return filepath.Join(s.dir, "audit", fmt.Sprintf("%012d", seq/1000), fmt.Sprintf("%020d.json", seq))
}

func readJSON(path string, dest any) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dest); err != nil {
		return fmt.Errorf("invalid policy ledger record: %w", err)
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return errors.New("trailing data in policy ledger")
	}
	return nil
}

// refresh is called under mu. Read through a revision committed by another
// process before answering a new authorization request.
func (s *Store) refresh() error {
	dir, err := os.Stat(filepath.Join(s.dir, "versions"))
	if err != nil {
		return err
	}
	if !os.SameFile(dir, s.versionsDir) {
		return errors.New("policy ledger directory changed")
	}
	// A missing middle revision must never revive older, broader access at
	// startup. Validate numbering after external directory changes.
	if s.checkedDir == nil || !s.checkedDir.ModTime().Equal(dir.ModTime()) {
		entries, err := os.ReadDir(filepath.Join(s.dir, "versions"))
		if err != nil {
			return err
		}
		count := uint64(0)
		var highest uint64
		for _, entry := range entries {
			name := entry.Name()
			if strings.HasPrefix(name, ".staging-") {
				continue
			}
			v, err := strconv.ParseUint(strings.TrimSuffix(name, ".json"), 10, 64)
			if err != nil || v == 0 || name != fmt.Sprintf("%020d.json", v) || !entry.Type().IsRegular() {
				return errors.New("invalid policy revision file")
			}
			count++
			highest = max(highest, v)
		}
		if count != highest {
			return errors.New("gap in policy history")
		}
		s.checkedDir = dir
	}
	if len(s.history) > 0 {
		if _, err := os.Stat(s.versionPath(uint64(len(s.history)))); err != nil {
			return fmt.Errorf("published revision unavailable: %w", err)
		}
	}
	for {
		v := uint64(len(s.history)) + 1
		var r storedRevision
		err := readJSON(s.versionPath(v), &r)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if r.Version != v || !validName(r.Actor) || r.PublishedAt.IsZero() || r.RestoredFrom >= v || (r.Operation != "publish" && r.Operation != "rollback") {
			return errors.New("invalid policy revision metadata")
		}
		snap, err := Compile(r.Policy)
		if err != nil {
			return fmt.Errorf("invalid stored policy version %d: %w", v, err)
		}
		s.snapshot = snap
		s.history = append(s.history, r.Revision)
	}
}

func (s *Store) Read() (uint64, *Snapshot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.refresh(); err != nil {
		return 0, s.empty, err
	}
	return uint64(len(s.history)), s.snapshot, nil
}

// Current fails closed to the empty policy when the authoritative ledger is
// unavailable. Read exposes the error to callers that can report it.
func (s *Store) Current() (uint64, *Snapshot) { v, snap, _ := s.Read(); return v, snap }

func (s *Store) History() ([]Revision, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.refresh(); err != nil {
		return nil, err
	}
	out := slices.Clone(s.history)
	slices.Reverse(out)
	return out, nil
}

func (s *Store) Publish(expected uint64, policy Policy, actor string) (uint64, error) {
	snap, err := Compile(policy)
	if err != nil {
		return 0, err
	}
	return s.install(expected, 0, snap, actor, "publish")
}

// Rollback appends a fresh version and records where its content came from.
// Version zero is the initial deny-all policy.
func (s *Store) Rollback(expected, target uint64, actor string) (uint64, error) {
	if target > expected {
		return 0, errors.New("rollback target is not a historical version")
	}
	snap := s.empty
	if target != 0 {
		var r storedRevision
		if err := readJSON(s.versionPath(target), &r); err != nil {
			return 0, err
		}
		if r.Version != target {
			return 0, errors.New("invalid rollback source")
		}
		var err error
		snap, err = Compile(r.Policy)
		if err != nil {
			return 0, err
		}
	}
	return s.install(expected, target, snap, actor, "rollback")
}

func (s *Store) install(expected, from uint64, snap *Snapshot, actor, operation string) (uint64, error) {
	if !validName(actor) {
		return 0, errors.New("authenticated publishing actor required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.refresh(); err != nil {
		return 0, err
	}
	current := uint64(len(s.history))
	if expected != current {
		// Retrying the same acknowledged-or-lost response is idempotent; a
		// different actor, policy or rollback target still conflicts.
		if current > expected {
			var previous storedRevision
			if err := readJSON(s.versionPath(expected+1), &previous); err != nil {
				return 0, err
			}
			if previous.Actor == actor && previous.Operation == operation && previous.RestoredFrom == from {
				old, err := Compile(previous.Policy)
				if err != nil {
					return 0, err
				}
				if old.Digest() == snap.Digest() {
					return expected + 1, nil
				}
			}
		}
		return current, ErrConflict
	}
	r := storedRevision{Revision: Revision{Operation: operation, Version: current + 1, Actor: actor, PublishedAt: time.Now().UTC(), RestoredFrom: from}, Policy: snap.policy}
	if err := installRecord(s.versionPath(r.Version), r); err != nil {
		if errors.Is(err, fs.ErrExist) {
			// Another process acquired the version. Check for an identical retry.
			if e := s.refresh(); e != nil {
				return 0, e
			}
			var winner storedRevision
			if e := readJSON(s.versionPath(r.Version), &winner); e != nil {
				return 0, e
			}
			other, e := Compile(winner.Policy)
			if e != nil {
				return 0, e
			}
			if winner.Actor == actor && winner.Operation == operation && winner.RestoredFrom == from && other.digest == snap.digest {
				return r.Version, nil
			}
			return uint64(len(s.history)), ErrConflict
		}
		return 0, err
	}
	s.snapshot = snap
	s.history = append(s.history, r.Revision)
	return r.Version, nil
}

// installRecord never exposes a partially written record to another reader.
func installRecord(path string, value any) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, ".staging-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err = json.NewEncoder(f).Encode(value); err == nil {
		err = f.Sync()
	}
	if closing := f.Close(); err == nil {
		err = closing
	}
	if err != nil {
		return err
	}
	if err = os.Link(f.Name(), path); err != nil {
		return err
	}
	return syncDirectory(dir)
}
func syncDirectory(path string) error {
	// Windows does not support flushing a directory handle. The record itself
	// was flushed before the atomic link operation.
	if runtime.GOOS == "windows" {
		return nil
	}
	d, err := os.Open(path)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

func knownRecord(path string) (bool, error) {
	_, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

// auditTail finds the newest committed event in logarithmic probes, including
// writes made by another process. Committed sequence numbers have no gaps.
func (s *Store) auditTail() (uint64, error) {
	first := s.lastAudit
	if first > 0 {
		ok, err := knownRecord(s.auditPath(first))
		if err != nil {
			return 0, err
		}
		if !ok {
			return 0, errors.New("audit ledger changed")
		}
	}
	lo := first
	step := uint64(1)
	for {
		hi := first + step
		if hi <= lo {
			return 0, errors.New("audit sequence exhausted")
		}
		available, err := knownRecord(s.auditPath(hi))
		if err != nil {
			return 0, err
		}
		if !available {
			for hi-lo > 1 {
				mid := lo + (hi-lo)/2
				found, err := knownRecord(s.auditPath(mid))
				if err != nil {
					return 0, err
				}
				if found {
					lo = mid
				} else {
					hi = mid
				}
			}
			s.lastAudit = lo
			return lo, nil
		}
		lo = hi
		step *= 2
	}
}

func (s *Store) Record(record AuditRecord) error {
	if !validName(record.Action) || len(record.Action) > 100 || len(record.Reason) > 200 {
		return errors.New("invalid audit action or reason")
	}
	record.At = time.Now().UTC()
	s.auditMu.Lock()
	defer s.auditMu.Unlock()
	for {
		last, err := s.auditTail()
		if err != nil {
			return err
		}
		path := s.auditPath(last + 1)
		if (last+1)%1000 == 0 || last == 0 {
			if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
				return err
			}
			if err := syncDirectory(filepath.Join(s.dir, "audit")); err != nil {
				return err
			}
		}
		err = installRecord(path, record)
		if errors.Is(err, fs.ErrExist) {
			continue
		}
		if err != nil {
			return err
		}
		s.lastAudit = last + 1
		return nil
	}
}

// Audit returns the latest decisions first. The number of files opened is
// bounded by the requested page, independent of all earlier decisions.
func (s *Store) Audit(limit int) ([]AuditRecord, error) {
	if limit <= 0 {
		limit = 50
	}
	limit = min(500, limit)
	s.auditMu.Lock()
	defer s.auditMu.Unlock()
	v, err := s.auditTail()
	if err != nil {
		return nil, err
	}
	out := make([]AuditRecord, 0, min(uint64(limit), v))
	for v > 0 && len(out) < limit {
		var r AuditRecord
		if err := readJSON(s.auditPath(v), &r); err != nil {
			return nil, err
		}
		out = append(out, r)
		v--
	}
	return out, nil
}
