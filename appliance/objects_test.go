package appliance

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/cwedgwood/glitr/lio"
)

// blockPersist makes every db write fail before its rename until the returned
// function is called.
func blockPersist(t *testing.T, c *Coordinator) (unblock func()) {
	t.Helper()
	tmp := c.dbPath + ".tmp"
	if err := os.Mkdir(tmp, 0o755); err != nil {
		t.Fatal(err)
	}
	return func() {
		if err := os.Remove(tmp); err != nil {
			t.Fatal(err)
		}
	}
}

// failDirSync makes dir impossible to open for a sync while files in it can
// still be written and renamed.
func failDirSync(t *testing.T, dir string) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("root is not stopped by permissions")
	}
	if err := os.Chmod(dir, 0o300); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
}

// The clone check reads the recorded machine, so a rollback that dropped it
// would let the next successful write erase it from disk.
func TestRollbackKeepsTheRecordedIdentity(t *testing.T) {
	c := bareCoordinator(t)
	c.st.TargetIQN, c.st.MachineID = IQNPrefix+machineA, machineA
	req := CreateRequest{Name: "v", Size: MinVolumeSize}

	unblock := blockPersist(t, c)
	if _, _, err := c.Create(context.Background(), KindVolume, req); err == nil {
		t.Fatal("the fixture must make the first write fail")
	}
	unblock()
	if _, _, err := c.Create(context.Background(), KindVolume, req); err != nil {
		t.Fatal(err)
	}

	got := readDB(t, filepath.Dir(c.dbPath))
	if got.TargetIQN != IQNPrefix+machineA || got.MachineID != machineA {
		t.Errorf("identity on disk after a rollback = %q, %q", got.TargetIQN, got.MachineID)
	}
}

// When the record write fails, Create either removes the bytes it just
// allocated or keeps them. Getting that backwards is unrecoverable in one
// direction, so the decision is its own function and is tested directly: the
// trigger (a rename that succeeded followed by a directory fsync that did not)
// cannot be forced portably.
func TestDropBytesKeepsAnObjectWhoseRecordIsAlreadyOnDisk(t *testing.T) {
	// The record is on disk; the bytes must stay, or the db names an object
	// that does not exist.
	notDurable := fmt.Errorf("writing %s: %w", "appliance.json", errPersistedNotDurable)
	if dropBytes(notDurable) {
		t.Error("bytes must be KEPT when the record is already on disk: deleting them " +
			"leaves a record naming an object that no longer exists")
	}
	// Everything else rolled the record back, so the bytes are orphaned and
	// nothing else knows the identifier yet.
	for name, err := range map[string]error{
		"disk full":   errors.New("no space left on device"),
		"read-only":   errors.New("read-only file system"),
		"marshalling": errors.New("json: unsupported value"),
	} {
		t.Run(name, func(t *testing.T) {
			if !dropBytes(err) {
				t.Errorf("bytes must be removed when the record was rolled back (%v)", err)
			}
		})
	}
}

// adoptObject makes a volume, lets edit change its backing file, and returns
// the coordinator before adoptStorage has looked at the result.
func adoptObject(t *testing.T, edit func(disk string)) (*Coordinator, *Object) {
	t.Helper()
	c := bareCoordinator(t)
	if _, _, err := c.Create(context.Background(), KindVolume, CreateRequest{Name: "v", Size: MinVolumeSize}); err != nil {
		t.Fatal(err)
	}
	o := c.st.Objects[0]
	edit(c.store.DiskPath(o.UUID))
	return c, o
}

func TestAMissingBackingFileIsReadyOnceRestored(t *testing.T) {
	c, o := adoptObject(t, func(disk string) {
		if err := os.Rename(disk, disk+".away"); err != nil {
			t.Fatal(err)
		}
	})
	if err := c.adoptStorage(true); err != nil {
		t.Fatal(err)
	}
	if o.State != stateMissing {
		t.Fatalf("state = %q without a backing file, want %q", o.State, stateMissing)
	}

	disk := c.store.DiskPath(o.UUID)
	if err := os.Rename(disk+".away", disk); err != nil {
		t.Fatal(err)
	}
	if err := c.adoptStorage(true); err != nil {
		t.Fatal(err)
	}
	if o.State != stateReady {
		t.Errorf("state = %q with the file back, want %q", o.State, stateReady)
	}
}

func TestAnUnreadableBackingFileIsNotMissing(t *testing.T) {
	c, o := adoptObject(t, func(disk string) {
		if err := os.Remove(disk); err != nil {
			t.Fatal(err)
		}
		// ELOOP, which root gets as well.
		if err := os.Symlink(disk, disk); err != nil {
			t.Fatal(err)
		}
	})
	if err := c.adoptStorage(true); err == nil {
		t.Errorf("startup went on with a file it could not examine, state %q", o.State)
	}
}

func TestATruncatedBackingFileIsWithheld(t *testing.T) {
	const short = MinVolumeSize - 4096
	c, o := adoptObject(t, func(disk string) {
		if err := os.Truncate(disk, short); err != nil {
			t.Fatal(err)
		}
	})
	host := &Host{UUID: hHolder, Name: "h", Bindings: Bindings{IQNs: []string{"iqn.x:h"}}}
	c.st.Hosts = []*Host{host}
	c.st.Connections = []*Connection{{ObjectUUID: o.UUID, HostUUID: host.UUID}}
	c.st.Exports[o.UUID] = 0

	if err := c.adoptStorage(true); err != nil {
		t.Fatal(err)
	}
	if n := len(c.desiredLIO().Backstores); n != 0 {
		t.Errorf("a file missing its tail was exported (state %q)", o.State)
	}
	_, err := c.Resize(context.Background(), KindVolume, "v", 2*MinVolumeSize)
	assertCode(t, err, http.StatusConflict, CodeUnsupportedState)
	if size, err := c.store.Size(o.UUID); err != nil || size != short {
		t.Errorf("backing file is %d bytes (%v), want it left at %d", size, err, short)
	}
}

// The same damage while running. Growing, copying or exporting the file would
// each present the lost tail as zeros.
func TestAFileTruncatedWhileRunningIsNotBuiltOn(t *testing.T) {
	ctx := context.Background()
	const short = MinVolumeSize - 4096
	for name, use := range map[string]func(*Coordinator) error{
		"resize": func(c *Coordinator) error {
			_, err := c.Resize(ctx, KindVolume, "v", 2*MinVolumeSize)
			return err
		},
		"copy": func(c *Coordinator) error {
			_, _, err := c.Create(ctx, KindVolume, CreateRequest{
				Name: "copy", Source: "v", SourceKind: KindVolume, Size: 2 * MinVolumeSize})
			return err
		},
		"connect": func(c *Coordinator) error {
			_, _, err := c.Connect(ctx, KindVolume, "v", "h", 0, true)
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			c, o := adoptObject(t, func(disk string) {
				if err := os.Truncate(disk, short); err != nil {
					t.Fatal(err)
				}
			})
			host := &Host{UUID: hHolder, Name: "h", Bindings: Bindings{IQNs: []string{"iqn.x:h"}}}
			c.st.Hosts = []*Host{host}

			assertCode(t, use(c), http.StatusConflict, CodeUnsupportedState)
			if size, err := c.store.Size(o.UUID); err != nil || size != short {
				t.Errorf("backing file is %d bytes (%v), want it left at %d", size, err, short)
			}
			if o.State != stateTruncated {
				t.Errorf("state = %q, want %q", o.State, stateTruncated)
			}
			if got := c.HealthSnapshot().Truncated; !slices.Equal(got, []string{"v"}) {
				t.Errorf("health reports %q as truncated, want v", got)
			}

			// Exported, it must not be withdrawn by the next reconcile.
			o.State = stateReady
			c.st.Connections = []*Connection{{ObjectUUID: o.UUID, HostUUID: host.UUID}}
			assertCode(t, use(c), http.StatusConflict, CodeUnsupportedState)
			if o.State != stateReady {
				t.Errorf("a refused request withdrew a live device (state %q)", o.State)
			}
		})
	}
}

// A grow interrupted before its record was saved leaves a longer file. Any
// larger size is still a valid grow.
func TestAGrowAfterAnInterruptedOneIsAccepted(t *testing.T) {
	good := p("10.0.0.1", 3260)
	c := portalTree(t, good)
	c.st.Portals = []lio.Portal{good}
	v := mustObject(t, c, "v", MinVolumeSize)
	if err := c.store.Resize(v.UUID, 4*MinVolumeSize); err != nil {
		t.Fatal(err)
	}

	if _, err := c.Resize(context.Background(), KindVolume, "v", 2*MinVolumeSize); err != nil {
		t.Fatalf("a valid grow was refused: %v", err)
	}
	if got := c.object(v.UUID).Capacity; got != 2*MinVolumeSize {
		t.Errorf("capacity = %d, want %d", got, 2*MinVolumeSize)
	}
}

// The record is in place even when its directory cannot be synced, so the
// kernel has to be told the new size.
func TestAGrowNotProvenDurableStillReachesTheKernel(t *testing.T) {
	good := p("10.0.0.1", 3260)
	c := portalTree(t, good)
	c.st.Portals = []lio.Portal{good}
	mustObject(t, c, "v", MinVolumeSize)
	c.applied = nil
	failDirSync(t, filepath.Dir(c.dbPath))

	_, err := c.Resize(context.Background(), KindVolume, "v", 2*MinVolumeSize)
	if !errors.Is(err, errPersistedNotDurable) {
		t.Fatalf("setup: want a directory sync failure, got %v", err)
	}
	if c.applied == nil {
		t.Error("the new size was recorded but never applied")
	}
}

// A grow that fails part way has still changed something, and an initiator
// that is never told to rescan keeps the old size.
func TestAFailedGrowSaysWhatItDid(t *testing.T) {
	const size = 2 * MinVolumeSize
	for _, tc := range []struct {
		name, outcome string
		rescan        bool
		stage         func(*testing.T, *Coordinator, Object)
	}{
		{"file not opened", outcomeFailed, false, func(t *testing.T, c *Coordinator, v Object) {
			if os.Geteuid() == 0 {
				t.Skip("root ignores permissions")
			}
			if err := os.Chmod(c.store.DiskPath(v.UUID), 0o400); err != nil {
				t.Fatal(err)
			}
		}},
		{"not recorded", outcomePartial, false, func(t *testing.T, c *Coordinator, _ Object) {
			blockPersist(t, c)
		}},
		{"not proven durable", outcomePartial, true, func(t *testing.T, c *Coordinator, _ Object) {
			failDirSync(t, filepath.Dir(c.dbPath))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, v, root := stageHolderAt(t, "")
			stageLive(t, c, root)
			tc.stage(t, c, v)
			e := newEvents(t)
			c.log = e.log

			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "/v1/volumes/"+v.Name+"/resize",
				strings.NewReader(fmt.Sprintf(`{"size":%d}`, size)))
			Handler(c).ServeHTTP(rec, req)
			if rec.Code == http.StatusOK {
				t.Fatal("setup: the grow must fail")
			}
			if got := strings.Contains(rec.Body.String(), "must rescan"); got != tc.rescan {
				t.Errorf("rescan advised = %v, want %v: %s", got, tc.rescan, rec.Body)
			}
			want(t, e.one(t, objectEvent(KindVolume, "resize")), "outcome", tc.outcome)
		})
	}
}

// A grow lengthens the file before the record, and a record that ends in a
// partial block has only its whole blocks served.
func TestABackingFileCoveringWhatIsServedIsReady(t *testing.T) {
	for name, capacity := range map[string]int64{
		"interrupted-grow": MinVolumeSize - 4096,
		"partial-block":    MinVolumeSize + 7,
	} {
		t.Run(name, func(t *testing.T) {
			c, o := adoptObject(t, func(string) {})
			o.Capacity = capacity
			if err := c.adoptStorage(true); err != nil {
				t.Fatal(err)
			}
			if o.State != stateReady {
				t.Errorf("state = %q, want %q", o.State, stateReady)
			}
		})
	}
}
