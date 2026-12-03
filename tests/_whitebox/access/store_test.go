package access

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
)

func TestDurableVersionRetriesAndRevocation(t *testing.T) {
	dir := t.TempDir()
	a, err := OpenStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	b, err := OpenStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	emptyVersion, initial := a.Current()
	if emptyVersion != 0 {
		t.Fatal(emptyVersion)
	}
	if _, err := initial.Decide(modelPrincipal(), "orders", nil, nil); !errors.Is(err, ErrDenied) {
		t.Fatal("new store grants access", err)
	}
	v, err := a.Publish(0, modelFixture(), "admin:1")
	if err != nil || v != 1 {
		t.Fatal(v, err)
	}
	v, snap, err := b.Read()
	if err != nil || v != 1 {
		t.Fatal(v, err)
	}
	pre := snap.Digest()
	if _, err = snap.Decide(modelPrincipal(), "orders", nil, nil); err != nil {
		t.Fatal(err)
	}
	if retry, err := b.Publish(0, modelFixture(), "admin:1"); retry != 1 || err != nil {
		t.Fatal("lost response retry", retry, err)
	}
	if _, err := b.Publish(0, Policy{}, "admin:2"); !errors.Is(err, ErrConflict) {
		t.Fatal("stale write", err)
	}
	if v, err := b.Publish(1, Policy{}, "admin:2"); v != 2 || err != nil {
		t.Fatal(v, err)
	}
	v, after := a.Current()
	if v != 2 || after.Digest() == pre {
		t.Fatal("stale snapshot", v)
	}
	if _, err := after.Decide(modelPrincipal(), "orders", nil, nil); !errors.Is(err, ErrDenied) {
		t.Fatal("stale grant", err)
	}
	if retry, err := a.Publish(0, modelFixture(), "admin:1"); retry != 1 || err != nil {
		t.Fatal("old receipt", retry, err)
	}
	if v, err := a.Rollback(2, 1, "admin:2"); v != 3 || err != nil {
		t.Fatal(v, err)
	}
	if v, err := b.Rollback(2, 1, "admin:2"); v != 3 || err != nil {
		t.Fatal("rollback retry", v, err)
	}
	reopened, err := OpenStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	v, latest := reopened.Current()
	if v != 3 || latest.Digest() != pre {
		t.Fatalf("restored content/version = %d, %s", v, latest.Digest())
	}
	h, err := reopened.History()
	if err != nil || len(h) != 3 || h[0].Operation != "rollback" || h[0].RestoredFrom != 1 || h[0].Actor != "admin:2" || h[2].Version != 1 {
		t.Fatal(h, err)
	}
	info, err := os.Stat(a.versionPath(1))
	if err != nil || info.Mode().Perm()&0077 != 0 {
		t.Fatal("insecure policy record", info, err)
	}
}

func TestConcurrentIndependentHandlesCAS(t *testing.T) {
	dir := t.TempDir()
	const workers = 12
	handles := make([]*Store, workers)
	for i := range handles {
		var err error
		handles[i], err = OpenStore(dir)
		if err != nil {
			t.Fatal(err)
		}
	}
	var wg sync.WaitGroup
	start := make(chan struct{})
	results := make(chan error, workers)
	for i, s := range handles {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, err := s.Publish(0, modelFixture(), fmt.Sprint("actor", i))
			results <- err
		}()
	}
	close(start)
	wg.Wait()
	close(results)
	success := 0
	for err := range results {
		if err == nil {
			success++
		} else if !errors.Is(err, ErrConflict) {
			t.Fatal(err)
		}
	}
	if success != 1 {
		t.Fatalf("expected one successful publisher, got %d", success)
	}
	for _, s := range handles {
		v, _, err := s.Read()
		if v != 1 || err != nil {
			t.Fatalf("v=%d err=%v", v, err)
		}
	}
}

func TestCorruptPolicyFailsClosed(t *testing.T) {
	for _, scenario := range []string{"damaged", "missing", "gap-after-restart", "replaced-directory"} {
		t.Run(scenario, func(t *testing.T) {
			dir := t.TempDir()
			s, err := OpenStore(dir)
			if err != nil {
				t.Fatal(err)
			}
			_, err = s.Publish(0, modelFixture(), "admin")
			if err != nil {
				t.Fatal(err)
			}
			switch scenario {
			case "damaged":
				if err = os.WriteFile(s.versionPath(2), []byte("{"), 0600); err != nil {
					t.Fatal(err)
				}
			case "missing":
				if err = os.Remove(s.versionPath(1)); err != nil {
					t.Fatal(err)
				}
			case "gap-after-restart":
				if _, err = s.Publish(1, Policy{}, "admin"); err != nil {
					t.Fatal(err)
				}
				if _, err = s.Rollback(2, 1, "admin"); err != nil {
					t.Fatal(err)
				}
				if err = os.Remove(s.versionPath(2)); err != nil {
					t.Fatal(err)
				}
				if _, err = OpenStore(dir); err == nil {
					t.Fatal("opened noncontiguous revisions")
				}
			case "replaced-directory":
				if err = os.Rename(filepath.Join(dir, "versions"), filepath.Join(dir, "previous")); err != nil {
					t.Fatal(err)
				}
				if err = os.Mkdir(filepath.Join(dir, "versions"), 0700); err != nil {
					t.Fatal(err)
				}
			}
			if _, _, err := s.Read(); err == nil {
				t.Fatal("unavailable ledger accepted")
			}
			_, snap := s.Current()
			if _, err := snap.Decide(modelPrincipal(), "orders", nil, nil); !errors.Is(err, ErrDenied) {
				t.Fatal("unavailable ledger returned cached grants", err)
			}
		})
	}
}

func TestAuditConcurrentAppendAndBoundedRead(t *testing.T) {
	dir := t.TempDir()
	a, err := OpenStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	b, err := OpenStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	const n = 25
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		s := a
		if i%2 == 1 {
			s = b
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- s.Record(AuditRecord{RequestID: fmt.Sprintf("r-%d", i), Tenant: "T1", Subject: "one", Action: "read", Reason: "policy_denied", Allowed: false, Version: 2, RuleIDs: []string{"finance"}})
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	b, err = OpenStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	history, err := b.Audit(100)
	if err != nil || len(history) != n {
		t.Fatal(len(history), err)
	}
	byRequest := map[string]bool{}
	for _, r := range history {
		if byRequest[r.RequestID] || r.At.IsZero() || r.Subject != "one" || r.Allowed || r.Version != 2 || !slices.Equal(r.RuleIDs, []string{"finance"}) {
			t.Fatalf("unexpected decision %+v", r)
		}
		byRequest[r.RequestID] = true
	}
	if err = b.Record(AuditRecord{RequestID: "new", Action: "discover", Allowed: true}); err != nil {
		t.Fatal(err)
	}
	recent, err := a.Audit(3)
	if err != nil || len(recent) != 3 || recent[0].RequestID != "new" {
		t.Fatal(recent, err)
	}
}
