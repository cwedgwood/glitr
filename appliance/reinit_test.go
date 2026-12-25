package appliance

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cwedgwood/glitr/lio"
	"github.com/cwedgwood/glitr/lio/configfs"
	"github.com/cwedgwood/glitr/storage"
)

// stageClone writes a database as if it had been made on another machine, with
// two objects in it, and returns the root.
func stageClone(t *testing.T, machineID string) (root string, wwns []string) {
	t.Helper()
	root = t.TempDir()
	store, err := storage.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	c := &Coordinator{
		store:  store,
		st:     db{Version: dbVersion, Exports: map[string]int{}},
		dbPath: filepath.Join(root, "appliance.json"),
	}
	for _, name := range []string{"db-1", "db-2"} {
		o, _, err := c.Create(context.Background(), KindVolume, CreateRequest{Name: name, Size: MinVolumeSize})
		if err != nil {
			t.Fatal(err)
		}
		wwns = append(wwns, o.WWN)
	}
	c.st.TargetIQN, c.st.MachineID = IQNPrefix+machineID, machineID
	c.st.Portals, c.st.PRStore = []lio.Portal{p("10.0.0.1", 3260)}, "of-the-original"
	c.st.Detached = map[string]detachment{c.st.Objects[0].UUID: {SavedPR: "1-a", Initiators: []string{"iqn.x:a"}}}
	if err := c.persist(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	return root, wwns
}

func readDB(t *testing.T, root string) db {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(root, "appliance.json"))
	if err != nil {
		t.Fatal(err)
	}
	var out db
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func machineIDFile(t *testing.T, id string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "machine-id")
	if err := os.WriteFile(p, []byte(id+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

// TestReinitAdoptKeepsTheDataAndChangesEveryWWN.
//
// The WWN is the half people forget. Renaming the target stops two appliances
// answering to one name, but an initiator identifies a DEVICE by its WWN, so a
// clone that kept them still presents the original's devices -- and multipath
// gathers same-WWN devices into one path set rather than reporting a conflict.
func TestReinitAdoptKeepsTheDataAndChangesEveryWWN(t *testing.T) {
	root, before := stageClone(t, machineA)
	var out bytes.Buffer

	if err := Reinit(ReinitOptions{
		Root: root, MachineIDPath: machineIDFile(t, machineB), Out: &out,
	}); err != nil {
		t.Fatal(err)
	}

	got := readDB(t, root)
	if got.MachineID != machineB {
		t.Errorf("machine = %q, want %q", got.MachineID, machineB)
	}
	if got.TargetIQN != IQNPrefix+machineB {
		t.Errorf("target IQN = %q, want one derived from this machine", got.TargetIQN)
	}
	if len(got.Objects) != 2 {
		t.Fatalf("adopt keeps the volumes, got %d", len(got.Objects))
	}
	for i, o := range got.Objects {
		if o.WWN == before[i] {
			t.Errorf("volume %q kept wwn %s; it would collide with the appliance this "+
				"was copied from", o.Name, o.WWN)
		}
		if o.WWN == "" {
			t.Errorf("volume %q has no wwn", o.Name)
		}
	}
	// Two volumes must not be given the SAME new wwn either.
	if got.Objects[0].WWN == got.Objects[1].WWN {
		t.Error("two volumes were given one wwn")
	}
	// Portals belong to the machine, not the database: a clone is on other
	// hardware with other addresses.
	if len(got.Portals) != 0 {
		t.Errorf("portals must be cleared so the next start adopts the flag: %v", got.Portals)
	}
	if got.Detached != nil {
		t.Errorf("detaches recorded against the old saved files were kept: %v", got.Detached)
	}
	if got.PRStore != "" {
		t.Error("the original's saved reservation directory would refuse the next start")
	}
	if !strings.Contains(out.String(), "NEW wwn") {
		t.Errorf("re-minting must be reported; an operator has to know the devices changed:\n%s", out.String())
	}
}

// Wipe sets the bytes aside rather than deleting them: "start empty" must not
// be a synonym for "destroy the copy".
func TestReinitWipeSetsVolumesAside(t *testing.T) {
	root, _ := stageClone(t, machineA)
	var out bytes.Buffer

	if err := Reinit(ReinitOptions{
		Root: root, Wipe: true, MachineIDPath: machineIDFile(t, machineB), Out: &out,
	}); err != nil {
		t.Fatal(err)
	}

	got := readDB(t, root)
	if len(got.Objects) != 0 || len(got.Connections) != 0 {
		t.Errorf("a wipe starts empty: %d objects, %d connections",
			len(got.Objects), len(got.Connections))
	}
	store, err := storage.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	if q := store.Quarantined(); len(q) != 2 {
		t.Errorf("the bytes must be set aside, not deleted: quarantined %v", q)
	}
}

func TestReinitWipeMovesNothingUntilTheRecordsAreSaved(t *testing.T) {
	for name, breakSave := range map[string]func(t *testing.T, root string){
		"not-saved": func(t *testing.T, root string) {
			blockPersist(t, &Coordinator{dbPath: filepath.Join(root, "appliance.json")})
		},
		"not-proven-durable": failDirSync,
	} {
		t.Run(name, func(t *testing.T) {
			root, _ := stageClone(t, machineA)
			breakSave(t, root)

			if err := Reinit(ReinitOptions{
				Root: root, Wipe: true, MachineIDPath: machineIDFile(t, machineB),
			}); err == nil {
				t.Fatal("setup: the save must fail")
			}
			store, err := storage.Open(root)
			if err != nil {
				t.Fatal(err)
			}
			if dirs, err := store.ObjectDirs(); err != nil || len(dirs) != 2 {
				t.Errorf("%d volume directories left in place (%v), want 2", len(dirs), err)
			}
		})
	}
}

// Keeping volumes needs the records that name them. A wipe drops the records
// anyway.
func TestReinitWithoutADatabase(t *testing.T) {
	for _, wipe := range []bool{false, true} {
		t.Run(fmt.Sprintf("wipe=%v", wipe), func(t *testing.T) {
			root, _ := stageClone(t, machineA)
			db := filepath.Join(root, "appliance.json")
			if err := os.Remove(db); err != nil {
				t.Fatal(err)
			}
			err := Reinit(ReinitOptions{Root: root, Wipe: wipe, MachineIDPath: machineIDFile(t, machineB)})
			if wipe {
				if err != nil {
					t.Errorf("wipe: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), db+".bak.") {
				t.Errorf("err = %v, want a refusal naming the backup", err)
			}
			if _, err := os.Stat(db); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("an empty database was written: %v", err)
			}
		})
	}
}

// A named IQN is taken instead of a derived one; the machine is still recorded,
// because that is what makes the NEXT clone detectable.
func TestReinitAcceptsAStatedIQN(t *testing.T) {
	root, _ := stageClone(t, machineA)
	const want = "iqn.2026-01.example:appliance-b"

	if err := Reinit(ReinitOptions{
		Root: root, TargetIQN: want, MachineIDPath: machineIDFile(t, machineB), Out: nil,
	}); err != nil {
		t.Fatal(err)
	}
	got := readDB(t, root)
	if got.TargetIQN != want {
		t.Errorf("target IQN = %q, want %q", got.TargetIQN, want)
	}
	if got.MachineID != machineB {
		t.Errorf("the machine must still be recorded: %q", got.MachineID)
	}
}

// After a reinit the appliance starts: the whole point is to clear the refusal.
func TestReinitClearsTheRefusal(t *testing.T) {
	root, _ := stageClone(t, machineA)
	idPath := machineIDFile(t, machineB)

	// Before: refuses.
	pre := &Coordinator{
		cfg:    Config{MachineIDPath: idPath},
		st:     db{Version: dbVersion, Exports: map[string]int{}},
		dbPath: filepath.Join(root, "appliance.json"),
	}
	if _, err := pre.load(); err != nil {
		t.Fatal(err)
	}
	if err := pre.adoptIdentity(); err == nil {
		t.Fatal("the staged database must be refused before reinit")
	}

	if err := Reinit(ReinitOptions{Root: root, MachineIDPath: idPath}); err != nil {
		t.Fatal(err)
	}

	post := &Coordinator{
		cfg:    Config{MachineIDPath: idPath},
		st:     db{Version: dbVersion, Exports: map[string]int{}},
		dbPath: filepath.Join(root, "appliance.json"),
	}
	if _, err := post.load(); err != nil {
		t.Fatal(err)
	}
	if err := post.adoptIdentity(); err != nil {
		t.Fatalf("after reinit the appliance must start: %v", err)
	}
	if post.cfg.TargetIQN != IQNPrefix+machineB {
		t.Errorf("effective IQN = %q", post.cfg.TargetIQN)
	}
}

// A power cut could still bring the old identity back.
func TestReinitReportsASaveNotProvenDurable(t *testing.T) {
	root, _ := stageClone(t, machineA)
	failDirSync(t, root)
	var out bytes.Buffer

	err := Reinit(ReinitOptions{Root: root, MachineIDPath: machineIDFile(t, machineB), Out: &out})
	if !errors.Is(err, errPersistedNotDurable) {
		t.Errorf("err = %v, want the failed directory sync", err)
	}
	if strings.Contains(out.String(), "done") {
		t.Errorf("reported as done:\n%s", out.String())
	}
}

func TestReinitRefusesWithoutARoot(t *testing.T) {
	if err := Reinit(ReinitOptions{}); err == nil {
		t.Error("a root is required")
	}
}

// The kernel keeps serving after the daemon stops, and an initiator may still
// be writing.
func TestReinitRefusesWhileVolumesAreServed(t *testing.T) {
	root, before := stageClone(t, machineA)
	live := t.TempDir()
	opts := ReinitOptions{Root: root, MachineIDPath: machineIDFile(t, machineB),
		LIO: lio.New(configfs.New(live))}
	bs := filepath.Join(live, "core", "fileio_0", backstoreName(readDB(t, root).Objects[0].UUID))
	if err := os.MkdirAll(bs, 0o755); err != nil {
		t.Fatal(err)
	}

	if err := Reinit(opts); err == nil || !strings.Contains(err.Error(), "still serving 1 volume") {
		t.Errorf("err = %v, want a refusal", err)
	}
	if got := readDB(t, root); got.MachineID != machineA || got.Objects[0].WWN != before[0] {
		t.Error("the database was changed by a refused reinit")
	}
	if err := os.Remove(bs); err != nil {
		t.Fatal(err)
	}
	if err := Reinit(opts); err != nil {
		t.Errorf("with nothing served: %v", err)
	}
	opts.LIO = lio.New(configfs.New(filepath.Join(live, "absent")))
	if err := Reinit(opts); err != nil {
		t.Errorf("with the LIO modules not loaded: %v", err)
	}
}
