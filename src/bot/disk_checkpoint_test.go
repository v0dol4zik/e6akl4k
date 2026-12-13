package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// Exercise a pressure sample without declaring the fixture writer quiescent.
func checkDiskWrite(ctx context.Context) error {
	b := diskScopeFrom(ctx).budget
	b.mu.Lock()
	b.sampleLocked(nil)
	b.mu.Unlock()
	return context.Cause(ctx)
}

func TestFinalReviewAdmissionCannotSpendTurnedOverBlocks(t *testing.T) {
	synctest.Test(t, reviewAdmissionAfterOverlappingWrites)
}

func reviewAdmissionAfterOverlappingWrites(t *testing.T) {
	const unit, floor int64 = 64 << 10, 512 << 20
	dir := t.TempDir()
	a, b := filepath.Join(dir, "source"), filepath.Join(dir, "output")
	var step int
	free := func() (int64, error) {
		if step == 2 {
			// Statfs after the workspace walk: the writer has unlinked its source.
			step++
			if err := os.Remove(a); err != nil {
				return 0, err
			}
		}
		available := floor + 3*unit - regularFileSize(a) - regularFileSize(b)
		if step == 1 {
			// Between Statfs and the walk: source and new output briefly coexist.
			step++
			if err := os.WriteFile(b, make([]byte, unit), 0600); err != nil {
				return 0, err
			}
		}
		return available, nil
	}
	budget := newDiskBudget(free, floor)
	lease, err := budget.reserve(t.Context(), 2*unit, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.release()
	work, finish, err := monitorDiskWrite(lease.bind(t.Context()), dir, 2*unit)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = finish()
		time.Sleep(diskSampleInterval)
		synctest.Wait()
	}()
	if err := os.WriteFile(a, make([]byte, unit), 0600); err != nil {
		t.Fatal(err)
	}
	budget.mu.Lock()
	step = 1
	budget.mu.Unlock()
	admitted, err := budget.reserve(t.Context(), 2*unit, false, nil)
	defer admitted.release()
	if !errors.Is(err, errDiskFull) {
		t.Fatalf("admitted %d KiB although only %d KiB was uncommitted (both Statfs reads: %d KiB above floor, existing unspent claim: %d KiB): lease=%t err=%v", 2*unit>>10, unit>>10, 2*unit>>10, unit>>10, admitted != nil, err)
	}
	if work.Err() != nil {
		t.Fatalf("existing writer stopped despite staying within its allowance: %v", context.Cause(work))
	}
	if step == 2 {
		// Implementations need not take a second Statfs reading. End the
		// overlapping phase explicitly before checking reconciliation.
		if err := os.Remove(a); err != nil {
			t.Fatal(err)
		}
		step++
	}
	if err := checkpointDiskWrite(work); err != nil {
		t.Fatal(err)
	}
	claim, err := budget.reserve(t.Context(), unit, false, nil)
	defer claim.release()
	if err != nil {
		t.Fatalf("the verified 64 KiB file did not recover 64 KiB of headroom: %v", err)
	}
}

func TestDiskCheckpointInvalidatedBeforeMutation(t *testing.T) {
	const unit, floor int64 = 64 << 10, reviewDiskFloor
	for _, mutation := range []string{"truncate", "replace", "delete"} {
		t.Run(mutation, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "audio.part")
			b := newDiskBudget(func() (int64, error) { return floor + 3*unit - regularFileSize(path), nil }, floor)
			ctx, finish, err := monitorDiskWrite(withDiskBudget(t.Context(), b), dir, 2*unit)
			if err != nil {
				t.Fatal(err)
			}
			defer finish()
			for range 2 {
				if err := os.WriteFile(path, make([]byte, unit), 0600); err != nil {
					t.Fatal(err)
				}
				if err := checkpointDiskWrite(ctx); err != nil {
					t.Fatal(err)
				}
				// Run two admissions against the same checkpoint; it credits just
				// enough for one reservation, independently of repeated samples.
				start := make(chan struct{})
				claims := make(chan *diskLease, 2)
				for range 2 {
					go func() {
						<-start
						claim, _ := b.reserve(ctx, unit, false, nil)
						claims <- claim
					}()
				}
				close(start)
				first, second := <-claims, <-claims
				first.release()
				second.release()
				if (first == nil) == (second == nil) {
					t.Fatalf("checkpoint should admit exactly one 64 KiB claim: %v, %v", first != nil, second != nil)
				}
				resumeDiskWrite(ctx)
				switch mutation {
				case "truncate":
					err = os.Truncate(path, 0)
				case "replace":
					other := filepath.Join(dir, "replacement")
					if err := os.WriteFile(other, nil, 0600); err != nil {
						t.Fatal(err)
					}
					err = os.Rename(other, path)
				case "delete":
					err = os.Remove(path)
				}
				if err != nil {
					t.Fatal(err)
				}
				if claim, err := b.reserve(ctx, unit+1, false, nil); !errors.Is(err, errDiskFull) {
					claim.release()
					t.Fatalf("%s left stale allocation credit: %v", mutation, err)
				}
			}
		})
	}
}

func TestDiskAdmissionWaitsForCheckpointReconciliation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const unit, floor int64 = 64 << 10, reviewDiskFloor
		dir := t.TempDir()
		path := filepath.Join(dir, "audio.part")
		entered, resume := make(chan struct{}), make(chan struct{})
		var pause bool // accessed with budget.mu held
		b := newDiskBudget(func() (int64, error) {
			if pause {
				pause = false
				close(entered)
				<-resume
			}
			return floor + 3*unit - regularFileSize(path), nil
		}, floor)
		ctx, finish, err := monitorDiskWrite(withDiskBudget(t.Context(), b), dir, 2*unit)
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			_ = finish()
			time.Sleep(diskSampleInterval)
			synctest.Wait()
		}()
		if err := os.WriteFile(path, make([]byte, unit), 0600); err != nil {
			t.Fatal(err)
		}
		b.mu.Lock()
		pause = true
		b.mu.Unlock()
		checked, admitted := make(chan error, 1), make(chan *diskLease, 1)
		go func() { checked <- checkpointDiskWrite(ctx) }()
		<-entered
		started := make(chan struct{})
		go func() {
			close(started)
			claim, _ := b.reserve(ctx, unit, false, nil)
			admitted <- claim
		}()
		<-started
		unlocked := b.mu.TryLock()
		if unlocked {
			b.mu.Unlock()
		}
		close(resume)
		if err := <-checked; err != nil {
			t.Fatal(err)
		}
		lease := <-admitted
		defer lease.release()
		if unlocked || lease == nil {
			t.Fatalf("checkpoint was unlocked=%t, 64 KiB admission succeeded=%t; want serialized admission with credit", unlocked, lease != nil)
		}
	})
}

func TestDiskLiveGrowthUsesOnlyUncommittedRoom(t *testing.T) {
	const unit, floor int64 = 64 << 10, reviewDiskFloor
	dir := t.TempDir()
	path := filepath.Join(dir, "audio.part")
	b := newDiskBudget(func() (int64, error) { return floor + 6*unit - regularFileSize(path), nil }, floor)
	other, err := b.reserve(t.Context(), 2*unit, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer other.release()
	work, finish, err := monitorDiskWrite(withDiskBudget(t.Context(), b), dir, unit)
	if err != nil {
		t.Fatal(err)
	}
	defer finish()
	if err := os.WriteFile(path, make([]byte, 2*unit), 0600); err != nil {
		t.Fatal(err)
	}
	if err := checkDiskWrite(work); err != nil {
		t.Fatalf("growth that fits even without allocation credit stopped the writer: %v", err)
	}
	if lease, err := b.reserve(t.Context(), 1, false, nil); !errors.Is(err, errDiskFull) {
		lease.release()
		t.Fatalf("safe growth did not retain the increased allowance: %v", err)
	}
}

func TestDiskLiveSamplesNeverCreditUnverifiedBytes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const unit, floor int64 = 64 << 10, reviewDiskFloor
		dir := t.TempDir()
		path := filepath.Join(dir, "audio.part")
		b := newDiskBudget(func() (int64, error) { return floor + 3*unit - regularFileSize(path), nil }, floor)
		ctx, finish, err := monitorDiskWrite(withDiskBudget(t.Context(), b), dir, 2*unit)
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			_ = finish()
			time.Sleep(diskSampleInterval)
			synctest.Wait()
		}()
		if err := os.WriteFile(path, make([]byte, unit), 0600); err != nil {
			t.Fatal(err)
		}
		for range 4 {
			time.Sleep(diskSampleInterval)
			synctest.Wait()
			if claim, err := b.reserve(ctx, unit, false, nil); !errors.Is(err, errDiskFull) {
				claim.release()
				t.Fatalf("a steady live writer was treated as quiescent: %v", err)
			}
		}
		if err := checkpointDiskWrite(ctx); err != nil {
			t.Fatal(err)
		}
		claim, err := b.reserve(ctx, unit, false, nil)
		defer claim.release()
		if err != nil {
			t.Fatalf("quiescence didn't reconcile the claim: %v", err)
		}
	})
}

func TestFinalReviewExhaustedWriterDoesNotDiscardOtherReadyAudio(t *testing.T) {
	const unit, floor int64 = 64 << 10, 512 << 20
	otherDir, offenderDir := t.TempDir(), t.TempDir()
	ready := filepath.Join(otherDir, "ready.mp3")
	oversize := filepath.Join(offenderDir, "audio.part")
	budget := newDiskBudget(func() (int64, error) {
		return floor + 2*unit - regularFileSize(ready) - regularFileSize(oversize), nil
	}, floor)
	ctx := withDiskBudget(t.Context(), budget)
	other, finishOther, err := monitorDiskWrite(ctx, otherDir, unit)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ready, make([]byte, unit/4), 0600); err != nil {
		t.Fatal(err)
	}
	if err := checkpointDiskWrite(other); err != nil {
		t.Fatal(err)
	}
	// The second job now only needs to verify the audio it already wrote.
	offender, finishOffender, err := monitorDiskWrite(ctx, offenderDir, unit)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(oversize, make([]byte, 2*unit), 0600); err != nil {
		t.Fatal(err)
	}
	if err := checkDiskWrite(offender); !errors.Is(err, errDiskFull) {
		t.Fatalf("oversized writer wasn't stopped: %v", err)
	}
	if err := os.Remove(oversize); err != nil {
		t.Fatal(err)
	}
	if claim, err := budget.reserve(ctx, unit, false, nil); !errors.Is(err, errDiskFull) {
		claim.release()
		t.Fatalf("the stopped writer's grant was released before cleanup completed: %v", err)
	}
	_ = finishOffender()
	claim, err := budget.reserve(ctx, unit, false, nil)
	defer claim.release()
	if err != nil {
		t.Fatalf("cleanup didn't release the stopped writer's grant: %v", err)
	}
	if err := finishOther(); err != nil {
		t.Fatalf("healthy job cannot keep its already written %d KiB: %v", regularFileSize(ready)>>10, err)
	}
}

func TestFinalReviewGrowthDoesNotDiscardSourceSharedWithOtherRequest(t *testing.T) {
	const unit, floor int64 = 64 << 10, 512 << 20
	h := newBatchHarness(t)
	a := h.app
	root := filepath.Join(a.downloader.downloadDir, "aaaaaaaa")
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	ready := filepath.Join(root, "ready.mp3")
	offenderDir := t.TempDir()
	oversize := filepath.Join(offenderDir, "audio.part")
	budget := newDiskBudget(func() (int64, error) {
		return floor + 3*unit - regularFileSize(ready) - regularFileSize(oversize), nil
	}, floor)
	a.disk = budget
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	var work sync.WaitGroup
	defer func() { cancel(); work.Wait() }()
	batch, err := budget.reserve(ctx, 2*unit, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer batch.release()
	promised, err := budget.reserve(ctx, unit, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer promised.release()
	item := diskReviewSingle("aaaaaaaaaaa", 1)
	written, resume := make(chan struct{}), make(chan struct{})
	first, second := make(chan error, 1), make(chan error, 1)
	work.Go(func() {
		results, err := a.prepareSource(batch.bind(ctx), item, "mp3", "128", func(ctx context.Context) ([]downloadResult, error) {
			writer, finish, err := monitorDiskWrite(ctx, root, unit)
			if err != nil {
				return nil, err
			}
			if err := os.WriteFile(ready, make([]byte, unit/4), 0600); err != nil {
				_ = finish()
				return nil, err
			}
			close(written)
			select {
			case <-resume:
			case <-ctx.Done():
			}
			if err := finish(); err != nil {
				return nil, err
			}
			return []downloadResult{{FilePath: ready, Session: "aaaaaaaa", disk: diskScopeFrom(writer).lease}}, nil
		})
		a.downloader.clearSessions(results)
		first <- err
	})
	select {
	case <-written:
	case err := <-first:
		t.Fatalf("shared writer didn't become ready: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	work.Go(func() {
		results, err := a.prepareSource(withDiskBudget(ctx, budget), item, "mp3", "128", func(context.Context) ([]downloadResult, error) {
			return nil, errors.New("the second recipient started a duplicate writer")
		})
		a.downloader.clearSessions(results)
		second <- err
	})
	waitReviewStage(t, ctx, "the second recipient to join", func() bool {
		a.sourceFlights.mu.Lock()
		defer a.sourceFlights.mu.Unlock()
		call := a.sourceFlights.calls[downloadIdentity(item.URL, "mp3", "128")]
		return call != nil && call.refs == 2
	})
	offender, finish, err := monitorDiskWrite(batch.bind(ctx), offenderDir, unit)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(oversize, make([]byte, 2*unit), 0600); err != nil {
		t.Fatal(err)
	}
	if err := checkDiskWrite(offender); !errors.Is(err, errDiskFull) {
		t.Fatalf("oversized writer wasn't stopped before consuming another claim: %v", err)
	}
	_ = finish()
	if err := os.Remove(oversize); err != nil {
		t.Fatal(err)
	}
	close(resume)
	if a, b := <-first, <-second; a != nil || b != nil {
		t.Fatalf("one growing track discarded safe shared audio for both recipients: %v, %v (free space never crossed the floor)", a, b)
	}
}

func TestFinalReviewCachedCollectionsDoNotNeedDisk(t *testing.T) {
	for _, mode := range []string{"ordinary_batch", "ordinary_without_preview", "streamed_batch", "playlist_snapshot"} {
		t.Run(mode, func(t *testing.T) {
			h := newBatchHarness(t)
			a := h.app
			a.disk = newDiskBudget(func() (int64, error) { return reviewDiskFloor - 1, nil }, reviewDiskFloor)
			a.disk.timeout = 0
			a.cfg.BatchStreamResults = mode == "streamed_batch"
			pending := pendingURL{ChatID: 10, UserID: 10, Delivery: "individual"}
			count := 2
			if mode == "playlist_snapshot" {
				count = playlistZIPThreshold + 1
				pending.URL = reviewPlaylistURL
				pending.Preview = mediaPreview{IsPlaylist: true, TrackCount: count}
			}
			for i := range count {
				id := fmt.Sprintf("video%06d", i)
				cacheTrack(t, h.state, id, id)
				if mode == "playlist_snapshot" {
					pending.Preview.PlaylistSnapshot = append(pending.Preview.PlaylistSnapshot, playlistTrack{ID: id, Title: id, Seconds: 1})
				} else {
					item := diskReviewSingle(id, 1)
					pending.Batch = append(pending.Batch, item.URL)
					if mode != "ordinary_without_preview" {
						pending.BatchPreviews = append(pending.BatchPreviews, item.Preview)
					}
				}
			}
			var report deliveryReport
			var err error
			if mode == "playlist_snapshot" {
				report, err = a.downloadAndSendPlaylistBatches(t.Context(), 10, pending, "mp3", "320", "en", nil, nil)
			} else {
				report, err = a.downloadBatch(t.Context(), 10, pending, "mp3", "320", "en", nil, nil)
			}
			if err != nil || report.Delivered != count || h.count("sendAudio", h.snapshot()) != count {
				t.Fatalf("%d ready file_ids required disk: delivered=%d err=%v", count, report.Delivered, err)
			}
		})
	}
}

// The publication review runs this on an isolated tmpfs, not a shared host disk.
func TestFinalReviewOpenUnlinkedBlocksAreStillCharged(t *testing.T) {
	const unit int64 = 1 << 20
	dir := t.TempDir()
	readFree := func() (int64, error) { return diskFree(filepath.Dir(dir)) }
	baseline, err := readFree()
	if err != nil {
		t.Fatal(err)
	}
	budget := newDiskBudget(readFree, baseline-2*unit)
	work, finish, err := monitorDiskWrite(withDiskBudget(t.Context(), budget), dir, unit)
	if err != nil {
		t.Fatal(err)
	}
	file, err := os.Create(filepath.Join(dir, "audio.mp3"))
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if _, err := file.Write(make([]byte, unit)); err != nil {
		t.Fatal(err)
	}
	if err := finish(); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(file.Name()); err != nil {
		t.Fatal(err)
	}
	// Even when the last directory is gone and the allowance is forgotten, the inode is live.
	if err := os.Remove(dir); err != nil {
		t.Fatal(err)
	}
	diskScopeFrom(work).lease.reconcile()
	if got := diskLeaseCount(budget); got != 0 {
		t.Fatalf("closed allowance still tracked: %d", got)
	}
	if claim, err := budget.reserve(t.Context(), unit+unit/2, false, nil); !errors.Is(err, errDiskFull) {
		claim.release()
		t.Fatalf("an open unlinked inode created phantom free space: %v", err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	claim, err := budget.reserve(t.Context(), unit+unit/2, false, nil)
	if err != nil {
		t.Fatalf("capacity not available again after last close: %v", err)
	}
	claim.release()
}

func TestFinalReviewRestartDoesNotForgetOrDoubleChargeLeftovers(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("requires an unprivileged user to provoke unlink failure")
	}
	const unit int64 = 1 << 20
	dir := t.TempDir()
	readFree := func() (int64, error) { return diskFree(dir) }
	baseline, err := readFree()
	if err != nil {
		t.Fatal(err)
	}
	old, stuck := filepath.Join(dir, "aaaaaaaa"), filepath.Join(dir, "bbbbbbbb")
	for _, session := range []string{old, stuck} {
		if err := os.Mkdir(session, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(session, "audio.mp3"), make([]byte, unit), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chmod(stuck, 0500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(stuck, 0700) })
	clearAbandonedSessions(dir)
	if _, err := os.Stat(old); !os.IsNotExist(err) || regularFileSize(filepath.Join(stuck, "audio.mp3")) != unit {
		t.Fatalf("expected cleanup to succeed for one session and fail for the other; old stat=%v", err)
	}
	budget := newDiskBudget(readFree, baseline-3*unit)
	claim, err := budget.reserve(t.Context(), unit+unit/2, false, nil)
	if err != nil {
		t.Fatalf("surviving file was charged more than once: %v", err)
	}
	claim.release()
	if claim, err := budget.reserve(t.Context(), 2*unit+unit/2, false, nil); !errors.Is(err, errDiskFull) {
		claim.release()
		t.Fatalf("physical space used by the surviving file was ignored: %v", err)
	}
}

func TestFinalReviewMeasurementsFailClosed(t *testing.T) {
	for _, kind := range []string{"free_space", "workspace_metadata"} {
		t.Run(kind, func(t *testing.T) {
			root := t.TempDir()
			var broken bool // accessed under budget.mu
			budget := newDiskBudget(func() (int64, error) {
				if broken {
					return 0, errors.New("test statfs failure")
				}
				return reviewDiskFloor + 1<<20, nil
			}, reviewDiskFloor)
			work, finish, err := monitorDiskWrite(withDiskBudget(t.Context(), budget), root, 64<<10)
			if err != nil {
				t.Fatal(err)
			}
			defer finish()
			if kind == "free_space" {
				budget.mu.Lock()
				broken = true
				budget.mu.Unlock()
			} else {
				if os.Geteuid() == 0 {
					t.Skip("requires an unprivileged user")
				}
				if err := os.Chmod(root, 0000); err != nil {
					t.Fatal(err)
				}
				defer os.Chmod(root, 0700)
			}
			if err := checkDiskWrite(work); !errors.Is(err, errDiskFull) || t.Context().Err() != nil {
				t.Fatalf("bad %s did not stop active writer with disk error: %v", kind, err)
			}
			if kind == "free_space" {
				if claim, err := budget.reserve(t.Context(), 1, false, nil); !errors.Is(err, errDiskFull) {
					claim.release()
					t.Fatalf("admission accepted with no free-space measurement: %v", err)
				}
			}
		})
	}
}
