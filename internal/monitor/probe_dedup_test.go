package monitor

import (
	"context"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// TestProbeAllNodes_NoProbeTargetMarksAvailable is the regression guard for the
// probe de-duplication refactor. The per-pool startup probe used to mark all
// nodes available when no probe target was configured. After removing it and
// routing all probing through the monitor, probeAllNodes must take over that
// role: with no probe target (entry.probe == nil), it marks every node
// initialCheckDone+available — otherwise nodes stay unchecked forever and the
// export / "healthy online" count both read zero.
func TestProbeAllNodes_NoProbeTargetMarksAvailable(t *testing.T) {
	// Empty ProbeTarget => probeReady=false, and Register without SetProbe leaves
	// entry.probe == nil, mirroring the "no probe target" runtime state.
	mgr, err := NewManager(Config{ProbeTarget: ""})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	if mgr.probeReady {
		t.Fatal("probeReady should be false with an empty probe target")
	}

	mgr.Register(NodeInfo{Tag: "n1", URI: "vless://a@a.com:443"})
	mgr.Register(NodeInfo{Tag: "n2", URI: "vless://b@b.com:443"})

	// StartPeriodicHealthCheck's !probeReady branch runs probeAllNodes once.
	mgr.StartPeriodicHealthCheck(5*time.Minute, 8*time.Second)

	snaps := mgr.SnapshotFiltered(true) // strict: InitialCheckDone && Available
	if len(snaps) != 2 {
		t.Fatalf("expected both nodes marked available without a probe target, got %d", len(snaps))
	}
	for _, s := range snaps {
		if !s.InitialCheckDone || !s.Available {
			t.Errorf("node %q: InitialCheckDone=%v Available=%v, want both true",
				s.Tag, s.InitialCheckDone, s.Available)
		}
	}
}

// TestClampProbeConcurrency_Bounds verifies the widened [8, 1024] range so large
// inventories can be configured for a fast initial sweep while small/invalid
// values still floor at a safe worker count.
func TestClampProbeConcurrency_Bounds(t *testing.T) {
	cases := []struct {
		in, want int
	}{
		{0, 32},    // unset -> default
		{-5, 32},   // invalid -> default
		{3, 8},     // below floor -> 8
		{8, 8},     // floor
		{512, 512}, // mid-range honored (the point of widening)
		{1024, 1024},
		{5000, 1024}, // above ceiling -> 1024
	}
	for _, c := range cases {
		if got := clampProbeConcurrency(c.in); got != c.want {
			t.Errorf("clampProbeConcurrency(%d) = %d, want %d", c.in, got, c.want)
		}
	}
}

func TestPeriodicHealthCheckWaitsAfterSweep(t *testing.T) {
	for _, duration := range []time.Duration{2 * time.Minute, 6 * time.Minute} {
		t.Run(duration.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				mgr, err := NewManager(Config{ProbeTarget: "127.0.0.1:80"})
				if err != nil {
					t.Fatal(err)
				}
				defer mgr.Stop()
				var calls atomic.Int32
				mgr.Register(NodeInfo{Tag: "fixture"}).SetProbe(func(ctx context.Context) (time.Duration, error) {
					calls.Add(1)
					timer := time.NewTimer(duration)
					defer timer.Stop()
					select {
					case <-ctx.Done():
						return 0, ctx.Err()
					case <-timer.C:
						return duration, nil
					}
				})
				const interval = 5 * time.Minute
				mgr.StartPeriodicHealthCheck(interval, 10*time.Minute)
				synctest.Wait()
				if calls.Load() != 1 {
					t.Fatalf("startup probes=%d, want 1", calls.Load())
				}
				time.Sleep(duration)
				synctest.Wait()
				for want := int32(1); want <= 3; want++ {
					time.Sleep(interval - time.Nanosecond)
					synctest.Wait()
					if calls.Load() != want {
						t.Fatalf("before full idle interval: probes=%d, want %d", calls.Load(), want)
					}
					time.Sleep(time.Nanosecond)
					synctest.Wait()
					if calls.Load() != want+1 {
						t.Fatalf("after idle interval: probes=%d, want %d", calls.Load(), want+1)
					}
					time.Sleep(duration)
					synctest.Wait()
				}
				mgr.Stop()
				synctest.Wait()
				time.Sleep(2 * interval)
				synctest.Wait()
				if calls.Load() != 4 {
					t.Fatalf("shutdown launched additional probes: %d", calls.Load())
				}
			})
		})
	}
}

func TestPeriodicHealthCheckSkipsActiveReloadSweep(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		mgr, err := NewManager(Config{ProbeTarget: "127.0.0.1:80"})
		if err != nil {
			t.Fatal(err)
		}
		defer mgr.Stop()
		release := make(chan struct{})
		var calls atomic.Int32
		mgr.Register(NodeInfo{Tag: "fixture"}).SetProbe(func(ctx context.Context) (time.Duration, error) {
			calls.Add(1)
			if calls.Load() == 2 {
				select {
				case <-ctx.Done():
					return 0, ctx.Err()
				case <-release:
				}
			}
			return time.Millisecond, nil
		})
		const interval = 5 * time.Minute
		mgr.StartPeriodicHealthCheck(interval, 20*time.Minute)
		synctest.Wait()
		time.Sleep(interval / 2)
		go mgr.ProbeAllNow(20 * time.Minute)
		synctest.Wait()
		time.Sleep(interval)
		synctest.Wait()
		close(release)
		synctest.Wait()
		if calls.Load() != 2 {
			t.Fatalf("periodic tick queued a redundant sweep after reload: %d probes", calls.Load())
		}
		time.Sleep(interval / 2)
		synctest.Wait()
		if calls.Load() != 3 {
			t.Fatalf("periodic probing did not resume: probes=%d, want 3", calls.Load())
		}
		mgr.Stop()
		synctest.Wait()
	})
}

func TestProbeAllNowCoalescesReloadDuringSweep(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		mgr, err := NewManager(Config{ProbeTarget: "127.0.0.1:80"})
		if err != nil {
			t.Fatal(err)
		}
		defer mgr.Stop()
		release := make(chan struct{})
		var calls atomic.Int32
		mgr.Register(NodeInfo{Tag: "old"}).SetProbe(func(ctx context.Context) (time.Duration, error) {
			calls.Add(1)
			select {
			case <-ctx.Done():
				return 0, ctx.Err()
			case <-release:
				return time.Millisecond, nil
			}
		})
		go mgr.ProbeAllNow(time.Minute)
		synctest.Wait()
		mgr.ClearNodes()
		mgr.Register(NodeInfo{Tag: "new"}).SetProbe(func(context.Context) (time.Duration, error) {
			calls.Add(1)
			return time.Millisecond, nil
		})
		for range 10 {
			mgr.ProbeAllNow(time.Minute)
		}
		close(release)
		synctest.Wait()
		if calls.Load() != 2 {
			t.Fatalf("coalesced reload probes=%d, want old and new node once each", calls.Load())
		}
		snaps := mgr.SnapshotFiltered(true)
		if len(snaps) != 1 || snaps[0].Tag != "new" {
			t.Fatalf("new node was not checked: %+v", snaps)
		}
		active, _, _, _, _ := mgr.ProbeSweepProgress()
		if active {
			t.Fatal("sweep stayed active after completion")
		}
	})
}
