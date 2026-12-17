package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// vmRecord is what a restarted controller needs to adopt a running VM: the
// part of a chVM that neither systemd nor cloud-hypervisor can tell it. The
// controller writes it before the VM's unit starts and removes it with the
// VM. Guest memory statistics are not in it; the guest reports them again
// within seconds.
type vmRecord struct {
	Version   int       `json:"version"`
	Runner    string    `json:"runner"`
	Org       string    `json:"org"`
	StartedAt time.Time `json:"startedAt"`
	// BootMemMiB, HotplugMemMiB and ControlPort are what the VM booted
	// with, which is not always what the adopting controller is given.
	BootMemMiB    int64 `json:"bootMemMiB"`
	HotplugMemMiB int64 `json:"hotplugMemMiB"`
	ControlPort   int   `json:"controlPort"`
	// JITConfig is present until the guest fetched it.
	JITConfig   string    `json:"jitConfig,omitempty"`
	JITServed   bool      `json:"jitServed"`
	CompletedAt time.Time `json:"completedAt,omitzero"`
}

const (
	vmRecordVersion = 1
	// maxGuestMemMiB bounds the memory sizes read from a record or a spec.
	maxGuestMemMiB = 1 << 24
)

func recordPath(workDir, runner string) string {
	return filepath.Join(workDir, runner+".record.json")
}

// saveRecord writes the VM's record from its current state. Writers take
// turns, so the record on disk is never older than a state change that
// already returned.
func (vm *chVM) saveRecord() error {
	vm.recordMu.Lock()
	defer vm.recordMu.Unlock()
	vm.mu.Lock()
	path := vm.recordPath
	r := vmRecord{
		Version:       vmRecordVersion,
		Runner:        vm.runner,
		Org:           vm.org,
		StartedAt:     vm.startedAt,
		BootMemMiB:    vm.mem.bootBytes / mib,
		HotplugMemMiB: (vm.mem.maxBytes - vm.mem.bootBytes) / mib,
		ControlPort:   vm.controlPort,
		JITServed:     vm.jitState == jitServed,
		CompletedAt:   vm.completedAt,
	}
	if !r.JITServed {
		r.JITConfig = vm.jit
	}
	vm.mu.Unlock()
	if path == "" {
		return nil
	}
	raw, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	return atomicWrite(path, raw, 0600)
}

// updateRecord saves the record after the VM's state changed. A failure is
// only logged: an adopting controller then offers a JIT config that was
// already used, or does not know the job completed, and neither ends the VM.
func (vm *chVM) updateRecord() {
	if err := vm.saveRecord(); err != nil && vm.logger != nil {
		vm.logger.Warn("saving VM record", "runner", vm.runner, "error", err)
	}
}

// removeRecord removes the record for good: a state change that comes later
// does not write it again.
func (vm *chVM) removeRecord() error {
	vm.recordMu.Lock()
	defer vm.recordMu.Unlock()
	vm.mu.Lock()
	path := vm.recordPath
	vm.mu.Unlock()
	if path == "" {
		return nil
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	vm.mu.Lock()
	vm.recordPath = ""
	vm.mu.Unlock()
	return nil
}

func (r vmRecord) validate(runner string) error {
	switch {
	case r.Version != vmRecordVersion:
		return fmt.Errorf("unknown record version %d", r.Version)
	case r.Runner != runner:
		return fmt.Errorf("record is of runner %q", r.Runner)
	case r.StartedAt.IsZero():
		return errors.New("record without start time")
	case r.BootMemMiB <= 0 || r.HotplugMemMiB <= 0 || r.BootMemMiB > maxGuestMemMiB || r.HotplugMemMiB > maxGuestMemMiB:
		return errors.New("record without usable guest memory sizes")
	case r.ControlPort <= 0:
		return errors.New("record without control port")
	case !r.JITServed && r.JITConfig == "":
		return errors.New("record without the JIT config the guest still needs")
	case !r.CompletedAt.IsZero() && r.CompletedAt.Before(r.StartedAt):
		return errors.New("record of a job completed before the VM started")
	}
	return nil
}

// readRecord reads the record of runner.
func readRecord(workDir, runner string) (vmRecord, error) {
	var r vmRecord
	raw, err := readBounded(recordPath(workDir, runner), 1<<20)
	if err != nil {
		return r, err
	}
	if err := json.Unmarshal(raw, &r); err != nil {
		return r, err
	}
	if r.Org == "" {
		return r, errors.New("record without organization")
	}
	return r, r.validate(runner)
}

var guestSystemParam = regexp.MustCompile(`(?:^| )init=(/nix/store/[^/ ]+)/`)

// recordFromSpec makes the record of a VM that has none, from the spec its
// supervisor read: a VM of a controller from before records existed, or one
// whose record was lost. Its organization is unknown until GitHub is asked.
// Its JIT config is gone with the controller that held it, so it counts as
// served: a guest that did not fetch it yet powers off, before it took a
// job, and the job gets another VM. guestSystem is the guest's system in
// the Nix store, to root; empty when the spec does not tell.
func recordFromSpec(workDir, runner string, controlPort int) (r vmRecord, guestSystem string, err error) {
	path := filepath.Join(workDir, runner+".json")
	fi, err := os.Stat(path)
	if err != nil {
		return r, "", err
	}
	raw, err := readBounded(path, 1<<20)
	if err != nil {
		return r, "", err
	}
	var spec vmSpec
	if err := json.Unmarshal(raw, &spec); err != nil {
		return r, "", err
	}
	r = vmRecord{Version: vmRecordVersion, Runner: spec.Runner, StartedAt: fi.ModTime(), ControlPort: controlPort, JITServed: true}
	arg := func(name string) string {
		if i := slices.Index(spec.CloudHypervisor, name); i >= 0 && i+1 < len(spec.CloudHypervisor) {
			return spec.CloudHypervisor[i+1]
		}
		return ""
	}
	for _, field := range strings.Split(arg("--memory"), ",") {
		key, value, _ := strings.Cut(field, "=")
		n, _ := strconv.ParseInt(strings.TrimSuffix(value, "M"), 10, 64)
		switch key {
		case "size":
			r.BootMemMiB = n
		case "hotplug_size":
			r.HotplugMemMiB = n
		}
	}
	if m := guestSystemParam.FindStringSubmatch(arg("--cmdline")); m != nil {
		guestSystem = m[1]
	}
	return r, guestSystem, r.validate(runner)
}

// adoption is a VM that may be adopted: its record, and for a VM without
// one what its spec tells.
type adoption struct {
	record      vmRecord
	fromSpec    bool
	guestSystem string
}

// adopt takes over the VMs a previous controller left running, so a
// controller restart does not end their jobs. A VM is adopted when its unit
// still runs and its record, or else its spec, is usable: it keeps its
// address and its guest image, gets its control socket back and counts for
// admission and memory like a VM this controller booted. What is not
// adopted, start removes. An error means the work dir cannot be read, and
// then nothing may be removed either.
func (p *chPool) adopt(ctx context.Context) error {
	entries, err := os.ReadDir(p.cfg.ch.workDir)
	if err != nil {
		return fmt.Errorf("listing the work dir to adopt VMs: %w", err)
	}
	// Units are named after addresses, so several runners can claim one:
	// files of an earlier VM at the address that were not removed.
	pattern := regexp.MustCompile(`^(` + regexp.QuoteMeta(p.cfg.name) + `-([0-9]+)-[0-9a-f]{8})(\.record)?\.json$`)
	runners := map[int][]string{}
	for _, e := range entries {
		if m := pattern.FindStringSubmatch(e.Name()); m != nil {
			octet, _ := strconv.Atoi(m[2])
			if !slices.Contains(runners[octet], m[1]) {
				runners[octet] = append(runners[octet], m[1])
			}
		}
	}
	now := time.Now()
	for octet, candidates := range runners {
		addr := vmAddress{subnet: p.addrs.subnet, octet: octet}
		// An error counts as running, as everywhere: better to adopt a VM
		// that is gone than to stop one that runs a job.
		if active, err := p.vms.active(ctx, vmUnit(p.cfg.name, addr)); err == nil && !active {
			continue
		}
		// A boot stops the unit at its address before it writes anything,
		// so the running unit is of the runner that started last.
		var best *adoption
		for _, runner := range candidates {
			a, err := p.loadAdoption(runner)
			if err != nil {
				p.logger.Warn("runner at a running VM's address has no usable record or spec", "runner", runner, "error", err)
				continue
			}
			if best == nil || a.record.StartedAt.After(best.record.StartedAt) {
				best = &a
			}
		}
		if best == nil {
			continue
		}
		runner := best.record.Runner
		if err := p.adoptVM(ctx, *best, addr, now); err != nil {
			p.logger.Warn("VM not adopted; it will be stopped", "runner", runner, "error", err)
			continue
		}
		p.logger.Info("adopted running VM", "runner", runner, "org", best.record.Org, "unit", vmUnit(p.cfg.name, addr), "age", now.Sub(best.record.StartedAt).Round(time.Second), "jitServed", best.record.JITServed, "fromSpec", best.fromSpec)
	}
	return nil
}

func (p *chPool) loadAdoption(runner string) (adoption, error) {
	r, recordErr := readRecord(p.cfg.ch.workDir, runner)
	if recordErr == nil {
		return adoption{record: r}, nil
	}
	r, guestSystem, err := recordFromSpec(p.cfg.ch.workDir, runner, p.cfg.ch.controlPort)
	if err != nil {
		return adoption{}, fmt.Errorf("record: %w; spec: %w", recordErr, err)
	}
	return adoption{record: r, fromSpec: true, guestSystem: guestSystem}, nil
}

func (p *chPool) adoptVM(ctx context.Context, a adoption, addr vmAddress, now time.Time) error {
	r := a.record
	mem := guestManifest{BootMemMiB: r.BootMemMiB, HotplugMemMiB: r.HotplugMemMiB}.vmMemory()
	// Until cloud-hypervisor tells the VM's size, it counts as fully grown,
	// which keeps admission closed: it may have grown that far.
	mem.actualBytes = mem.maxBytes
	vm := p.newVM(r.Runner, addr, r.Org, r.StartedAt, mem)
	if actual, err := p.vms.memory(ctx, vm.dir); err == nil && actual > 0 {
		vm.mem.actualBytes = actual
	}
	vm.controlPort = r.ControlPort
	vm.watchedFrom = now
	vm.completedAt = r.CompletedAt
	vm.ownerUnknown = a.fromSpec
	if r.JITServed {
		vm.jitState = jitServed
	} else {
		vm.jit = r.JITConfig
	}
	p.mu.Lock()
	claimed := p.addrs.claim(addr)
	if claimed {
		p.running[r.Runner] = vm
	}
	p.mu.Unlock()
	if !claimed {
		return fmt.Errorf("address %s is taken or outside the pool", addr.ip())
	}
	if err := p.listenControl(vm); err != nil {
		p.mu.Lock()
		delete(p.running, r.Runner)
		p.addrs.release(addr)
		p.mu.Unlock()
		return fmt.Errorf("control socket: %w", err)
	}
	// A VM from before GC roots existed has none; its guest system is what
	// it still reads from the store.
	if a.guestSystem != "" {
		if err := p.addGCRoot(r.Runner, a.guestSystem); err != nil {
			p.logger.Warn("rooting the guest system of an adopted VM", "runner", r.Runner, "error", err)
		}
	}
	go serveControl(vm.ln, vm)
	return nil
}

// resolveOwners asks GitHub which scale set has the runner of each VM that
// was adopted from its spec, and puts the answer into a record. While a VM's
// owner is unknown no VM boots: the job of that VM would get a second one. A
// runner that no scale set has, e.g. because its job is over, makes a VM
// that runs to its end and counts for no scale set.
func (p *chPool) resolveOwners(ctx context.Context) {
	p.mu.Lock()
	sets := p.sets
	var unknown []*chVM
	for _, vm := range p.running {
		if vm.ownerUnknown {
			unknown = append(unknown, vm)
		}
	}
	p.mu.Unlock()
	for _, vm := range unknown {
		var owner *scaleSet
		asked := true
		for _, s := range sets {
			if s.client == nil {
				continue
			}
			lookupCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			runner, err := s.client.GetRunnerByName(lookupCtx, vm.runner)
			cancel()
			if err != nil {
				p.logger.Warn("looking up the owner of an adopted VM", "runner", vm.runner, "org", s.org, "error", err)
				asked = false
			} else if runner != nil && runner.Name == vm.runner {
				owner = s
				break
			}
		}
		if owner == nil && !asked {
			continue
		}
		p.mu.Lock()
		vm.ownerUnknown = false
		if owner != nil {
			vm.mu.Lock()
			vm.org = owner.org
			vm.mu.Unlock()
			vm.set = owner
		}
		p.mu.Unlock()
		if owner != nil {
			vm.updateRecord()
		} else {
			p.logger.Warn("adopted VM's runner is unknown to GitHub; it runs to its end and counts for no scale set", "runner", vm.runner)
		}
	}
}

// addGCRoot keeps target alive in the Nix store for as long as the VM: a
// deploy replaces the guest manifest of new VMs, and the garbage collector
// must not take the image a running VM still reads through its shares.
func (p *chPool) addGCRoot(runner, target string) error {
	dir := p.cfg.ch.gcRootDir
	if dir == "" {
		return nil
	}
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	link := filepath.Join(dir, runner)
	if current, err := os.Readlink(link); err == nil && current == target {
		return nil
	}
	return os.Symlink(target, link)
}

func (p *chPool) removeGCRoot(runner string) {
	if p.cfg.ch.gcRootDir == "" {
		return
	}
	if err := os.Remove(filepath.Join(p.cfg.ch.gcRootDir, runner)); err != nil && !errors.Is(err, os.ErrNotExist) {
		p.logger.Warn("removing GC root", "runner", runner, "error", err)
	}
}

// removeStaleGCRoots removes the GC roots of this controller's VMs that are
// gone; adopted maps the address of every adopted VM to its runner.
func (p *chPool) removeStaleGCRoots(adopted map[int]string) {
	if p.cfg.ch.gcRootDir == "" {
		return
	}
	entries, _ := os.ReadDir(p.cfg.ch.gcRootDir)
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	for _, runner := range leftovers(p.cfg.name, nil, names, adopted).runners {
		p.removeGCRoot(runner)
	}
}
