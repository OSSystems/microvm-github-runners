package main

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/actions/scaleset"
)

// fetchJIT fetches the VM's JIT config as its guest does and waits for the
// record to show the delivery, which handleControl notes after its reply.
func (e *chTestEnv) fetchJIT(t *testing.T, vm *chVM) {
	t.Helper()
	if reply := controlCall(t, vsockPortSocket(vm.dir, 5001), `{"op":"jitconfig"}`); reply["jitconfig"] != "jit-for-"+vm.runner {
		t.Fatalf("jitconfig reply = %v", reply)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		r, err := readRecord(e.pool.cfg.ch.workDir, vm.runner)
		if err == nil && r.JITServed && r.JITConfig == "" {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("record after delivery: %+v, %v", r, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// replaceController ends the controller as a kill does, its listeners gone
// and their socket files left, and makes the one that follows it over the
// same work dir, units and taps, with manifest m. The new one has adopted
// nothing yet.
func (e *chTestEnv) replaceController(m guestManifest) {
	old := e.pool
	for _, vm := range old.running {
		if ln, ok := vm.ln.(*net.UnixListener); ok {
			ln.SetUnlinkOnClose(false)
			ln.Close()
		}
	}
	e.vms.mu.Lock()
	// Every boot first stops what may be left at its address; only what the
	// new controller stops counts from here on.
	e.vms.stopped = nil
	e.vms.leftover = nil
	for unit, live := range e.vms.live {
		if live {
			e.vms.leftover = append(e.vms.leftover, unit)
		}
	}
	e.vms.mu.Unlock()
	e.pool = &chPool{
		cfg:      old.cfg,
		logger:   old.logger,
		manifest: m,
		addrs:    newAddressPool([3]byte{10, 231, 0}),
		account:  old.account,
		self:     "/bin/microvm-scaleset-new",
		cpus:     old.cpus,
		vms:      e.vms,
		host:     e.host,
		net:      e.net,
		kick:     make(chan struct{}, 1),
		running:  map[string]*chVM{},
	}
}

// restart replaces the controller and lets the new one adopt and start with
// sets, by default the test's scale set.
func (e *chTestEnv) restart(t *testing.T, m guestManifest, sets ...*scaleSet) {
	t.Helper()
	e.replaceController(m)
	if sets == nil {
		sets = []*scaleSet{e.set}
	}
	for _, s := range sets {
		s.assigned, s.waiting = 0, 0
		s.backend = e.pool
	}
	if err := e.pool.adopt(context.Background()); err != nil {
		t.Fatal(err)
	}
	e.pool.start(context.Background(), sets)
}

func specKernel(t *testing.T, vm *chVM) string {
	t.Helper()
	raw, err := os.ReadFile(vm.specPath)
	if err != nil {
		t.Fatal(err)
	}
	var spec vmSpec
	if err := json.Unmarshal(raw, &spec); err != nil {
		t.Fatal(err)
	}
	i := slices.Index(spec.CloudHypervisor, "--kernel")
	return spec.CloudHypervisor[i+1]
}

const statsRequest = `{"op":"stats","memAvailableKiB":1048576,"memTotalKiB":2097152,"psiSomeAvg10":0,"psiFullAvg10":0}`

// The deploy scenario: the guest manifest changes while a VM runs a job. The
// restarted controller keeps that VM to the end of its job, and the next VM
// boots from the new manifest.
func TestCHRestartKeepsRunningJobAndBootsNewGuest(t *testing.T) {
	e := newCHTestEnv(t)
	if got := e.desired(1); got != 1 {
		t.Fatalf("runners = %d, want 1", got)
	}
	old := e.only(t)
	e.fetchJIT(t, old)

	next := testManifest()
	next.Kernel = "/nix/store/kernel-new/bzImage"
	next.BootMemMiB = 4096
	e.restart(t, next)

	if len(e.vms.stopped) != 0 || len(e.removed) != 0 || len(e.net.deleted) != 0 {
		t.Fatalf("the restart stopped %v, removed runners %v, deleted taps %v", e.vms.stopped, e.removed, e.net.deleted)
	}
	adopted := e.only(t)
	if adopted.runner != old.runner || adopted.set != e.set || adopted.addr != old.addr || adopted.jitState != jitServed || !adopted.startedAt.Equal(old.startedAt) {
		t.Fatalf("adopted %+v", adopted)
	}
	if adopted.mem.bootBytes != 2048*mib {
		t.Fatalf("adopted VM sized by the new manifest: boot %d MiB", adopted.mem.bootBytes/mib)
	}
	// The guest reaches the new controller on the socket it always used.
	if reply := controlCall(t, vsockPortSocket(adopted.dir, 5001), statsRequest); reply["ok"] != true {
		t.Fatalf("stats reply = %v", reply)
	}
	if adopted.pending() != 0 {
		t.Fatal("stats did not reach the adopted VM")
	}
	if reply := controlCall(t, vsockPortSocket(adopted.dir, 5001), `{"op":"jitconfig"}`); reply["error"] == nil {
		t.Fatalf("a used JIT config was served again: %v", reply)
	}

	// GitHub still reports the running job, and assigns one more.
	if got := e.desired(2); got != 2 {
		t.Fatalf("runners = %d, want the adopted VM and one new", got)
	}
	if len(e.vms.booted) != 2 {
		t.Fatalf("booted %d VMs in total, want 2", len(e.vms.booted))
	}
	var fresh *chVM
	for _, vm := range e.pool.running {
		if vm != adopted {
			fresh = vm
		}
	}
	if fresh.addr.octet != 11 || fresh.mem.bootBytes != 4096*mib {
		t.Fatalf("new VM at .%d with %d MiB", fresh.addr.octet, fresh.mem.bootBytes/mib)
	}
	if got := specKernel(t, fresh); got != next.Kernel {
		t.Fatalf("new VM boots %s, want the new manifest's %s", got, next.Kernel)
	}
	if got := specKernel(t, adopted); got != testManifest().Kernel {
		t.Fatalf("running VM's spec changed to %s", got)
	}

	// The old job completes: its VM powers off and only it goes.
	e.set.HandleJobCompleted(context.Background(), &scaleset.JobCompleted{RunnerName: adopted.runner})
	e.vms.live[adopted.unit] = false
	if got := e.desired(1); got != 1 {
		t.Fatalf("runners after the old job = %d, want 1", got)
	}
	if e.only(t) != fresh || !e.vms.live[fresh.unit] {
		t.Fatalf("the new VM did not outlive the old one: live %v", e.vms.live)
	}
	for _, path := range []string{adopted.dir, adopted.specPath, adopted.recordPath} {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s kept: %v", path, err)
		}
	}
	if e.pool.addrs.used[10] || !e.pool.addrs.used[11] {
		t.Fatalf("addresses in use: %v", e.pool.addrs.used)
	}
}

// A job GitHub assigned just before the restart has a VM that did not fetch
// its JIT config yet: the new controller serves the same config, once.
func TestCHRestartServesPendingJITConfig(t *testing.T) {
	e := newCHTestEnv(t)
	e.desired(1)
	runner := e.only(t).runner
	e.restart(t, testManifest())
	vm := e.only(t)
	if len(e.vms.stopped) != 0 || vm.jitState != jitWaiting {
		t.Fatalf("stopped %v, JIT state %d", e.vms.stopped, vm.jitState)
	}
	if vm.runner != runner {
		t.Fatalf("adopted %s, want %s", vm.runner, runner)
	}
	e.fetchJIT(t, vm)
	e.restart(t, testManifest())
	if vm := e.only(t); vm.jitState != jitServed || vm.jit != "" {
		t.Fatalf("second restart offers the JIT config again: state %d", vm.jitState)
	}
	// The job was assigned before the restarts; it has its VM, so no other
	// boots for it.
	if got := e.desired(1); got != 1 || len(e.vms.booted) != 1 {
		t.Fatalf("runners %d, boots %d", got, len(e.vms.booted))
	}
}

// What cannot be adopted is removed as before: a VM whose unit ended while
// no controller ran, and a running unit with neither record nor spec.
func TestCHRestartRemovesWhatItCannotAdopt(t *testing.T) {
	e := newCHTestEnv(t)
	e.desired(2)
	var ended, noSpec *chVM
	for _, vm := range e.pool.running {
		switch vm.addr.octet {
		case 10:
			ended = vm
		case 11:
			noSpec = vm
		}
	}
	e.vms.live[ended.unit] = false
	os.Remove(noSpec.recordPath)
	os.WriteFile(noSpec.specPath, []byte(`{}`), 0600)
	e.restart(t, testManifest())
	if len(e.pool.running) != 0 || len(e.pool.addrs.used) != 0 {
		t.Fatalf("adopted %v", e.pool.running)
	}
	if !slices.Equal(e.vms.stopped, []string{noSpec.unit}) {
		t.Fatalf("stopped %v", e.vms.stopped)
	}
	if len(e.removed) != 2 || len(e.net.taps) != 0 {
		t.Fatalf("runners removed %v, taps left %v", e.removed, e.net.taps)
	}
	if entries, _ := os.ReadDir(e.pool.cfg.ch.workDir); len(entries) != 0 {
		t.Fatalf("left in work dir: %v", entries)
	}
}

// The deploy that brings records in meets VMs without one, and a record can
// be lost: such a VM is adopted from its spec, and GitHub tells which
// organization its runner belongs to.
func TestCHRestartAdoptsVMWithoutRecord(t *testing.T) {
	for name, damage := range map[string]func(*chVM){
		"no record":      func(vm *chVM) { os.Remove(vm.recordPath) },
		"invalid record": func(vm *chVM) { os.WriteFile(vm.recordPath, []byte(`{"version":99}`), 0600) },
	} {
		t.Run(name, func(t *testing.T) {
			e := newCHTestEnv(t)
			roots := filepath.Join(t.TempDir(), "roots")
			e.desired(1)
			// The earlier controller made no GC roots.
			e.pool.cfg.ch.gcRootDir = roots
			old := e.only(t)
			damage(old)
			other := &scaleSet{org: "other", id: 8, logger: e.set.logger, client: testRunnerClient{
				lookup: func(string) (*scaleset.RunnerReference, error) { return nil, nil },
			}}
			e.restart(t, testManifest(), other, e.set)
			vm := e.only(t)
			if len(e.vms.stopped) != 0 || vm.runner != old.runner || vm.set != e.set || vm.jitState != jitServed || vm.mem.bootBytes != 2048*mib || vm.mem.maxBytes != (2048+1048576)*mib {
				t.Fatalf("stopped %v, adopted %+v", e.vms.stopped, vm)
			}
			if r, err := readRecord(e.pool.cfg.ch.workDir, vm.runner); err != nil || r.Org != "example" || !r.JITServed {
				t.Fatalf("record = %+v, %v", r, err)
			}
			if got := e.desired(1); got != 1 || len(e.vms.booted) != 1 {
				t.Fatalf("runners %d, boots %d: the running job got another VM", got, len(e.vms.booted))
			}
			// The guest system named by init= in the VM's command line.
			if target, err := os.Readlink(filepath.Join(roots, vm.runner)); err != nil || target != "/nix/store/system" {
				t.Fatalf("GC root = %q, %v", target, err)
			}
		})
	}
}

// A record is enough: the controller does not need the spec again.
func TestCHRestartAdoptsVMWithoutSpec(t *testing.T) {
	e := newCHTestEnv(t)
	e.desired(1)
	os.Remove(e.only(t).specPath)
	e.restart(t, testManifest())
	if vm := e.only(t); len(e.vms.stopped) != 0 || vm.set != e.set || vm.jitState != jitWaiting {
		t.Fatalf("stopped %v, adopted %+v", e.vms.stopped, vm)
	}
}

// A controller can die between the delivery of a JIT config and its record.
// The record then says the guest still waits for it, but the guest has it
// and reports: the watchdog must not take that VM for one that never came
// up.
func TestCHRestartAfterUnrecordedJITDelivery(t *testing.T) {
	e := newCHTestEnv(t)
	e.desired(1)
	old := e.only(t)
	before, err := os.ReadFile(old.recordPath)
	if err != nil {
		t.Fatal(err)
	}
	e.fetchJIT(t, old)
	if err := os.WriteFile(old.recordPath, before, 0600); err != nil {
		t.Fatal(err)
	}
	e.restart(t, testManifest())
	vm := e.only(t)
	if vm.jitState != jitWaiting {
		t.Fatalf("JIT state %d, want the stale waiting state", vm.jitState)
	}
	controlCall(t, vsockPortSocket(vm.dir, 5001), statsRequest)
	vm.watchedFrom = time.Now().Add(-jitTimeout - time.Second)
	if got := e.desired(1); got != 1 || len(e.vms.stopped) != 0 || len(e.vms.booted) != 1 {
		t.Fatalf("runners %d, stopped %v, boots %d: a reporting VM was replaced", got, e.vms.stopped, len(e.vms.booted))
	}
}

// Units are named after addresses. Files of an earlier VM at the address of
// a running one must not make the controller adopt the earlier runner and
// remove the running VM's files.
func TestCHRestartPicksTheRunningVMAtAReusedAddress(t *testing.T) {
	e := newCHTestEnv(t)
	e.desired(1)
	live := e.only(t)
	work := e.pool.cfg.ch.workDir
	// Sorts before any real runner at .10.
	const stale = "ci-10-00000000"
	for _, suffix := range []string{".json", ".record.json"} {
		raw, err := os.ReadFile(filepath.Join(work, live.runner+suffix))
		if err != nil {
			t.Fatal(err)
		}
		var fields map[string]any
		json.Unmarshal(raw, &fields)
		fields["runner"] = stale
		fields["startedAt"] = live.startedAt.Add(-time.Hour)
		raw, _ = json.Marshal(fields)
		os.WriteFile(filepath.Join(work, stale+suffix), raw, 0600)
		os.Chtimes(filepath.Join(work, stale+suffix), time.Now(), live.startedAt.Add(-time.Hour))
	}
	os.Mkdir(filepath.Join(work, stale), 0700)
	e.known[stale] = 55
	e.restart(t, testManifest())
	if vm := e.only(t); vm.runner != live.runner || len(e.vms.stopped) != 0 {
		t.Fatalf("adopted %s, stopped %v", vm.runner, e.vms.stopped)
	}
	entries, _ := os.ReadDir(work)
	var left []string
	for _, entry := range entries {
		left = append(left, entry.Name())
	}
	if !slices.Equal(left, []string{live.runner, live.runner + ".json", live.runner + ".record.json"}) {
		t.Fatalf("left in work dir: %v", left)
	}
	if !slices.Equal(e.removed, []int64{55}) || e.net.taps["ghrunner10"] != os.Getuid() || len(e.net.deleted) != 0 {
		t.Fatalf("runners removed %v, taps %v, deleted %v", e.removed, e.net.taps, e.net.deleted)
	}
}

// While GitHub does not tell whose runner a VM adopted from its spec has, no
// VM boots: the job of that VM would get a second one.
func TestCHUnknownOwnerHoldsBootsUntilGitHubAnswers(t *testing.T) {
	e := newCHTestEnv(t)
	e.desired(1)
	os.Remove(e.only(t).recordPath)
	client := e.set.client.(testRunnerClient)
	lookup, down := client.lookup, true
	client.lookup = func(name string) (*scaleset.RunnerReference, error) {
		if down {
			return nil, errors.New("GitHub does not answer")
		}
		return lookup(name)
	}
	e.set.client = client
	e.restart(t, testManifest())
	vm := e.only(t)
	if len(e.vms.stopped) != 0 || vm.set != nil || !vm.ownerUnknown {
		t.Fatalf("stopped %v, set %v, owner unknown %v", e.vms.stopped, vm.set, vm.ownerUnknown)
	}
	// One job runs on the adopted VM, one waits.
	if e.desired(2); len(e.vms.booted) != 1 || !strings.Contains(e.admissionNow(), "unknown owner") {
		t.Fatalf("boots %d, admission %q", len(e.vms.booted), e.admissionNow())
	}
	down = false
	if got := e.desired(2); got != 2 || len(e.vms.booted) != 2 || vm.set != e.set {
		t.Fatalf("runners %d, boots %d, set %v", got, len(e.vms.booted), vm.set)
	}
	if r, err := readRecord(e.pool.cfg.ch.workDir, vm.runner); err != nil || r.Org != "example" {
		t.Fatalf("record = %+v, %v", r, err)
	}
}

// A runner that GitHub does not know any more, its job being over, does not
// hold boots.
func TestCHAdoptedVMUnknownToGitHubCountsForNoScaleSet(t *testing.T) {
	e := newCHTestEnv(t)
	e.desired(1)
	old := e.only(t)
	os.Remove(old.recordPath)
	delete(e.known, old.runner)
	e.restart(t, testManifest())
	if vm := e.only(t); vm.set != nil || vm.ownerUnknown || len(e.vms.stopped) != 0 {
		t.Fatalf("set %v, owner unknown %v, stopped %v", vm.set, vm.ownerUnknown, e.vms.stopped)
	}
	if got := e.desired(1); got != 1 || len(e.pool.running) != 2 {
		t.Fatalf("runners %d, VMs %d", got, len(e.pool.running))
	}
}

// An adopted VM whose size cloud-hypervisor does not tell may have grown to
// its maximum, so nothing boots next to it until the size is known.
func TestCHAdoptedVMOfUnknownSizeClosesAdmission(t *testing.T) {
	e := newCHTestEnv(t)
	e.desired(1)
	old := e.only(t)
	e.vms.mem[old.dir] = -1
	e.restart(t, testManifest())
	vm := e.only(t)
	if vm.mem.actualBytes != vm.mem.maxBytes || !strings.Contains(e.admissionNow(), "committed") {
		t.Fatalf("actual %d GiB, admission %q", vm.mem.actualBytes/gib, e.admissionNow())
	}
	e.vms.mem[old.dir] = 5 * gib
	e.pool.controlMemory(context.Background(), time.Now())
	if vm.mem.actualBytes != 5*gib || e.admissionNow() != "" {
		t.Fatalf("actual %d GiB, admission %q", vm.mem.actualBytes/gib, e.admissionNow())
	}
}

// An adopted VM keeps the control port it booted with when the flag changes.
func TestCHAdoptedVMKeepsItsControlPort(t *testing.T) {
	e := newCHTestEnv(t)
	e.desired(1)
	e.pool.cfg.ch.controlPort = 5002
	e.restart(t, testManifest())
	adopted := e.only(t)
	if reply := controlCall(t, vsockPortSocket(adopted.dir, 5001), statsRequest); reply["ok"] != true {
		t.Fatalf("stats reply on the old port = %v", reply)
	}
	e.desired(2)
	for _, vm := range e.pool.running {
		if vm != adopted {
			if reply := controlCall(t, vsockPortSocket(vm.dir, 5002), statsRequest); reply["ok"] != true {
				t.Fatalf("stats reply on the new port = %v", reply)
			}
		}
	}
}

// A JIT delivery that ends after the VM is gone does not bring its record
// back.
func TestCHLateJITDeliveryDoesNotRecreateTheRecord(t *testing.T) {
	e := newCHTestEnv(t)
	e.desired(1)
	vm := e.only(t)
	path := vm.recordPath
	_, delivered, err := vm.takeJITConfig()
	if err != nil {
		t.Fatal(err)
	}
	e.vms.live[vm.unit] = false
	e.desired(0)
	delivered(true)
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) || len(e.pool.running) != 0 {
		t.Fatalf("record after teardown: %v", err)
	}
}

// A work dir that cannot be listed hides the VMs that run; the controller
// must stop there and not go on to remove them.
func TestCHAdoptFailsWithoutWorkDir(t *testing.T) {
	e := newCHTestEnv(t)
	e.replaceController(testManifest())
	e.pool.cfg.ch.workDir = filepath.Join(e.pool.cfg.ch.workDir, "missing")
	if err := e.pool.adopt(context.Background()); err == nil {
		t.Fatal("adopt went on without the work dir")
	}
}

// A deploy that removes an organization does not end its running job; the VM
// is tended to its end and counts for no scale set.
func TestCHRestartKeepsVMOfRemovedOrganization(t *testing.T) {
	e := newCHTestEnv(t)
	e.desired(1)
	other := &scaleSet{org: "other", id: 8, logger: e.set.logger, client: e.set.client}
	e.restart(t, testManifest(), other)
	e.set = other
	vm := e.only(t)
	if vm.set != nil || vm.org != "example" || len(e.vms.stopped) != 0 {
		t.Fatalf("set %v, org %s, stopped %v", vm.set, vm.org, e.vms.stopped)
	}
	e.pool.controlMemory(context.Background(), time.Now())
	if got := e.desired(1); got != 1 || len(e.pool.running) != 2 {
		t.Fatalf("runners of the new organization %d, VMs %d", got, len(e.pool.running))
	}
	e.vms.live[vm.unit] = false
	e.desired(1)
	if left := e.only(t); left == vm || !e.vms.live[left.unit] {
		t.Fatalf("VM of the removed organization kept, or the other stopped: live %v", e.vms.live)
	}
}

// An adopted VM is tended before the scale sets register, and the watchdog
// waits for its guest from the adoption on, not from its boot.
func TestCHAdoptedVMIsTendedBeforeRegistration(t *testing.T) {
	e := newCHTestEnv(t)
	e.desired(1)
	first := e.only(t)
	e.fetchJIT(t, first)
	first.startedAt = time.Now().Add(-6 * time.Hour)
	if err := first.saveRecord(); err != nil {
		t.Fatal(err)
	}
	e.vms.mem[first.dir] = 9 * gib

	e.replaceController(testManifest())
	if err := e.pool.adopt(context.Background()); err != nil {
		t.Fatal(err)
	}
	vm := e.only(t)
	if vm.set != nil || vm.mem.actualBytes != 9*gib {
		t.Fatalf("set %v, actual %d GiB", vm.set, vm.mem.actualBytes/gib)
	}
	now := time.Now()
	if reason := vm.expired(now); reason != "" {
		t.Fatalf("adopted VM expired at once: %s", reason)
	}
	if reason := vm.expired(now.Add(jitTimeout + time.Second)); reason != "guest never reported" {
		t.Fatalf("a silent adopted VM is kept: %q", reason)
	}
	// Its guest is short of memory and gets a plug with no scale set yet.
	controlCall(t, vsockPortSocket(vm.dir, 5001), `{"op":"stats","memAvailableKiB":1024,"memTotalKiB":9437184,"psiSomeAvg10":40,"psiFullAvg10":0}`)
	e.pool.controlMemory(context.Background(), time.Now())
	if e.vms.resized[vm.dir] != 10*gib {
		t.Fatalf("resized %v", e.vms.resized)
	}
}

// Every VM roots the guest manifest it booted from until it is gone, so the
// garbage collector cannot take the image of a VM that outlives a deploy.
func TestCHGuestImageGCRoots(t *testing.T) {
	e := newCHTestEnv(t)
	roots := filepath.Join(t.TempDir(), "roots")
	e.pool.cfg.ch.gcRootDir = roots
	e.pool.cfg.ch.guestManifest = "/nix/store/old-guest.json"
	e.desired(1)
	vm := e.only(t)
	// The root of a VM that is long gone, and one of another controller.
	os.Symlink("/nix/store/older-guest.json", filepath.Join(roots, "ci-200-0badc0de"))
	os.Symlink("/nix/store/their-guest.json", filepath.Join(roots, "other-10-0badc0de"))

	e.pool.cfg.ch.guestManifest = "/nix/store/new-guest.json"
	e.restart(t, testManifest())
	want := map[string]string{vm.runner: "/nix/store/old-guest.json", "other-10-0badc0de": "/nix/store/their-guest.json"}
	check := func() {
		t.Helper()
		got := map[string]string{}
		entries, _ := os.ReadDir(roots)
		for _, entry := range entries {
			got[entry.Name()], _ = os.Readlink(filepath.Join(roots, entry.Name()))
		}
		if len(got) != len(want) {
			t.Fatalf("roots = %v, want %v", got, want)
		}
		for name, target := range want {
			if got[name] != target {
				t.Fatalf("roots = %v, want %v", got, want)
			}
		}
	}
	check()

	e.desired(2)
	for _, v := range e.pool.running {
		if v.runner != vm.runner {
			want[v.runner] = "/nix/store/new-guest.json"
		}
	}
	check()
	e.vms.live[vm.unit] = false
	e.desired(1)
	delete(want, vm.runner)
	check()
}

func TestReadRecordRejects(t *testing.T) {
	dir := t.TempDir()
	start := time.Now()
	good := vmRecord{Version: 1, Runner: "ci-10-0badc0de", Org: "example", StartedAt: start, BootMemMiB: 2048, HotplugMemMiB: 4096, ControlPort: 5001, JITConfig: "jit"}
	tests := map[string]func(*vmRecord){
		"":                             func(*vmRecord) {},
		"unknown record version":       func(r *vmRecord) { r.Version = 2 },
		"record is of runner":          func(r *vmRecord) { r.Runner = "ci-11-0badc0de" },
		"without organization":         func(r *vmRecord) { r.Org = "" },
		"without start time":           func(r *vmRecord) { r.StartedAt = time.Time{} },
		"guest memory sizes":           func(r *vmRecord) { r.BootMemMiB = 0 },
		"usable guest memory sizes":    func(r *vmRecord) { r.HotplugMemMiB = 1 << 40 },
		"without control port":         func(r *vmRecord) { r.ControlPort = 0 },
		"JIT config":                   func(r *vmRecord) { r.JITConfig = "" },
		"completed before the VM star": func(r *vmRecord) { r.CompletedAt = start.Add(-time.Hour) },
	}
	for want, change := range tests {
		r := good
		change(&r)
		raw, _ := json.Marshal(r)
		os.WriteFile(recordPath(dir, "ci-10-0badc0de"), raw, 0600)
		_, err := readRecord(dir, "ci-10-0badc0de")
		if (want == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), want)) {
			t.Errorf("want %q, got %v", want, err)
		}
	}
}

func TestLeftoversKeepAdoptedVMs(t *testing.T) {
	l := leftovers("ci", []string{"ghr-ci-11.service", "ghr-ci-12.service"},
		[]string{"ci-11-0badc0de", "ci-11-0badc0de.json", "ci-11-0badc0de.record.json", "ci-11-deadbeef", "ci-12-0badc0de", "ci-12-0badc0de.record.json"},
		map[int]string{11: "ci-11-0badc0de"})
	if !slices.Equal(l.units, []string{"ghr-ci-12.service"}) ||
		!slices.Equal(l.paths, []string{"ci-11-deadbeef", "ci-12-0badc0de", "ci-12-0badc0de.record.json"}) ||
		!slices.Equal(l.runners, []string{"ci-11-deadbeef", "ci-12-0badc0de"}) ||
		!slices.Equal(l.taps, []string{"ghrunner12"}) {
		t.Fatalf("leftovers = %+v", l)
	}
}
