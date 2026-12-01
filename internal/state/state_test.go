package state

import (
	"os"
	"sync"
	"testing"
	"time"
)

func TestValidateGhostName(t *testing.T) {
	valid := []string{"ghost1", "tx", "obs-rx", "peer_01"}
	for _, name := range valid {
		if err := ValidateGhostName(name); err != nil {
			t.Errorf("expected %q to be valid, got %v", name, err)
		}
	}
	invalid := []string{"", "-bad", "has space", "a/b", "waytoolongghostname123456"}
	for _, name := range invalid {
		if err := ValidateGhostName(name); err == nil {
			t.Errorf("expected %q to be invalid, got nil", name)
		}
	}
}

func TestSaveAndLoad(t *testing.T) {
	lanName := "test-state-unit"
	t.Cleanup(func() { _ = os.RemoveAll(LanDir(lanName)) })

	orig := &LanState{
		Name:      lanName,
		Bridge:    "ghostlan-br0",
		Subnet:    "10.99.0.0/24",
		GatewayIP: "10.99.0.1",
		BaseDir:   LanDir(lanName),
		CreatedAt: time.Now().UTC().Truncate(time.Second),
		Ghosts: map[string]*Ghost{
			"ghost1": {
				Name:     "ghost1",
				NetNS:    "ghostlan-ghost1",
				HostVeth: "gl-veth1",
				PeerVeth: "eth0",
				IP:       "10.99.0.11/24",
				LinkUp:   true,
				HomeDir:  LanDir(lanName) + "/ghost1",
			},
		},
	}

	if err := Save(orig); err != nil {
		t.Fatalf("Save failed: %v", err)
	}
	loaded, err := Load(lanName)
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	g, err := loaded.Ghost("ghost1")
	if err != nil {
		t.Fatalf("Ghost lookup failed: %v", err)
	}
	if g.IP != "10.99.0.11/24" {
		t.Errorf("expected IP 10.99.0.11/24, got %s", g.IP)
	}

	lans, err := List()
	if err != nil {
		t.Fatalf("List failed: %v", err)
	}
	found := false
	for _, l := range lans {
		if l.Name == lanName {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("expected %q in List() output", lanName)
	}
}

func TestWithLockSerializesConcurrentWrites(t *testing.T) {
	lanName := "test-lock-unit"
	t.Cleanup(func() {
		_ = os.RemoveAll(LanDir(lanName))
		_ = os.Remove(RootBaseDir + "/" + lanName + ".lock")
	})

	initState := &LanState{
		Name:   lanName,
		Ghosts: map[string]*Ghost{"g1": {Name: "g1", Procs: map[string]*Proc{}}},
	}
	if err := Save(initState); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			err := WithLock(lanName, func() error {
				s, err := Load(lanName)
				if err != nil {
					return err
				}
				id := time.Now().Format("150405.000000") + "-" + string(rune('a'+idx))
				s.Ghosts["g1"].Procs[id] = &Proc{ID: id, PID: 100 + idx, Status: "running"}
				return Save(s)
			})
			if err != nil {
				t.Errorf("WithLock %d failed: %v", idx, err)
			}
		}(i)
	}
	wg.Wait()

	final, err := Load(lanName)
	if err != nil {
		t.Fatal(err)
	}
	if got := len(final.Ghosts["g1"].Procs); got != 8 {
		t.Fatalf("expected 8 procs after serialized updates, got %d", got)
	}
}
