package idemarchive_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"zoiko.io/bank-reconciliation-svc/internal/idemarchive"
	"zoiko.io/bank-reconciliation-svc/internal/store"
)

type fakeStore struct {
	archiveCalls []time.Time
	batches      []int // what each ArchiveCompletedCommands call returns
	archiveErr   error
	diffs        []string
	verifyErr    error
	statsErr     error
	tenants      []string
}

func (f *fakeStore) ArchiveCompletedCommands(_ context.Context, tenant string, olderThan time.Time, _ int) (int, error) {
	f.tenants = append(f.tenants, tenant)
	f.archiveCalls = append(f.archiveCalls, olderThan)
	if f.archiveErr != nil {
		return 0, f.archiveErr
	}
	if len(f.batches) == 0 {
		return 0, nil
	}
	n := f.batches[0]
	f.batches = f.batches[1:]
	return n, nil
}
func (f *fakeStore) VerifyCommandArchive(context.Context, string, int) ([]string, error) {
	return f.diffs, f.verifyErr
}
func (f *fakeStore) IdempotencyStats(context.Context, string) (*store.IdempotencyStats, error) {
	return &store.IdempotencyStats{HotClaims: 7}, f.statsErr
}

var now = time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC)

func TestPass_AgeIsNeverBelowThe30DayMinimum(t *testing.T) {
	f := &fakeStore{}
	for _, age := range []time.Duration{0, time.Hour, 29 * 24 * time.Hour} {
		f.archiveCalls = nil
		idemarchive.Pass(context.Background(), f, "t1", age, 10, now)
		if got, want := f.archiveCalls[0], now.Add(-store.MinIdempotencyArchiveAge); !got.Equal(want) {
			t.Fatalf("age %v: cutoff %v, want %v", age, got, want)
		}
	}
	f.archiveCalls = nil
	idemarchive.Pass(context.Background(), f, "t1", 90*24*time.Hour, 10, now)
	if want := now.Add(-90 * 24 * time.Hour); !f.archiveCalls[0].Equal(want) {
		t.Fatalf("a longer configured age is honoured: %v", f.archiveCalls[0])
	}
}

func TestPass_ArchivesInBatchesUntilAShortBatch(t *testing.T) {
	f := &fakeStore{batches: []int{10, 10, 4}}
	r := idemarchive.Pass(context.Background(), f, "t1", 0, 10, now)
	if r.Err != nil || r.Archived != 24 || len(f.archiveCalls) != 3 {
		t.Fatalf("got %+v calls %d", r, len(f.archiveCalls))
	}
	if r.Stats == nil || r.Stats.HotClaims != 7 {
		t.Fatalf("stats missing: %+v", r)
	}
}

func TestPass_ReportsDifferencesAndStopsOnError(t *testing.T) {
	f := &fakeStore{diffs: []string{"p|/v1/a|k1"}}
	if r := idemarchive.Pass(context.Background(), f, "t1", 0, 10, now); len(r.Differences) != 1 || r.Err != nil {
		t.Fatalf("a difference must be reported: %+v", r)
	}
	boom := errors.New("db down")
	f = &fakeStore{archiveErr: boom}
	if r := idemarchive.Pass(context.Background(), f, "t1", 0, 10, now); !errors.Is(r.Err, boom) || r.Stats != nil {
		t.Fatalf("an archive error stops the pass: %+v", r)
	}
	f = &fakeStore{verifyErr: boom}
	if r := idemarchive.Pass(context.Background(), f, "t1", 0, 10, now); !errors.Is(r.Err, boom) || r.Stats != nil {
		t.Fatalf("a verify error is reported, not hidden: %+v", r)
	}
}

func TestRun_NoTenantsOrNoIntervalDoesNothing(t *testing.T) {
	f := &fakeStore{}
	idemarchive.Run(context.Background(), f, idemarchive.Config{Interval: time.Hour}, nil)
	idemarchive.Run(context.Background(), f, idemarchive.Config{Tenants: []string{"t1"}}, nil)
	if len(f.archiveCalls) != 0 {
		t.Fatal("no tenants or no interval must archive nothing (and never touch the nil logger)")
	}
}
