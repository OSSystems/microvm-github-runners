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
	// BootMemMiB and HotplugMemMiB are from the guest manifest the VM booted
	// from, which is not always the one the adopting controller has.
	BootMemMiB    int64 `json:"bootMemMiB"`
	HotplugMemMiB int64 `json:"hotplugMemMiB"`
	// JITConfig is present until the guest fetched it.
	JITConfig   string    `json:"jitConfig,omitempty"`
	JITServed   bool      `json:"jitServed"`
	CompletedAt time.Time `json:"completedAt,omitzero"`
}

const vmRecordVersion = 1

func recordPath(workDir, runner string) string {
	return filepath.Join(workDir, runner+".record.json")
}

// saveRecord writes the VM's record.
func (vm *chVM) saveRecord() error {
	vm.mu.Lock()
	defer vm.mu.Unlock()
	return vm.writeRecordLocked()
}

// saveRecordLocked updates the record after the VM's state changed. A failure
// is only logged: an adopting controller then offers a JIT config that was
// already used, or does not know the job completed, and the VM still ends by
// itself. The caller holds vm.mu.
func (vm *chVM) saveRecordLocked() {
	if err := vm.writeRecordLocked(); err != nil && vm.logger != nil {
		vm.logger.Warn("saving VM record", "runner", vm.runner, "error", err)
	}
}

func (vm *chVM) writeRecordLocked() error {
	if vm.recordPath == "" {
		return nil
	}
	r := vmRecord{
		Version:       vmRecordVersion,
		Runner:        vm.runner,
		Org:           vm.org,
		StartedAt:     vm.startedAt,
		BootMemMiB:    vm.bootMemMiB,
		HotplugMemMiB: vm.hotplugMiB,
		JITServed:     vm.jitState == jitServed,
		CompletedAt:   vm.completedAt,
	}
	if !r.JITServed {
		r.JITConfig = vm.jit
	}
	raw, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	return atomicWrite(vm.recordPath, raw, 0600)
}

// readRecord reads the record of runner and checks it against what the
// controller derives from the runner's name.
func readRecord(workDir, runner string) (vmRecord, error) {
	var r vmRecord
	raw, err := readBounded(recordPath(workDir, runner), 1<<20)
	if err != nil {
		return r, err
	}
	if err := json.Unmarshal(raw, &r); err != nil {
		return r, err
	}
	switch {
	case r.Version != vmRecordVersion:
		return r, fmt.Errorf("unknown record version %d", r.Version)
	case r.Runner != runner:
		return r, fmt.Errorf("record is of runner %q", r.Runner)
	case r.Org == "" || r.StartedAt.IsZero():
		return r, errors.New("incomplete record")
	case r.BootMemMiB <= 0 || r.HotplugMemMiB <= 0:
		return r, errors.New("record without guest memory sizes")
	case !r.JITServed && r.JITConfig == "":
		return r, errors.New("record without the JIT config the guest still needs")
	}
	return r, nil
}

// recordFromSpec makes the record of a VM that has none, from the spec its
// supervisor read: a VM of a controller from before records existed, or one
// whose record was lost. Its organization is unknown until start asks
// GitHub. Its JIT config is gone with the controller that held it, so it
// counts as served: a guest that did not fetch it yet powers off, before it
// took a job, and the job gets another VM.
func recordFromSpec(workDir, runner string) (vmRecord, error) {
	r := vmRecord{Version: vmRecordVersion, Runner: runner, JITServed: true}
	path := filepath.Join(workDir, runner+".json")
	fi, err := os.Stat(path)
	if err != nil {
		return r, err
	}
	r.StartedAt = fi.ModTime()
	raw, err := readBounded(path, 1<<20)
	if err != nil {
		return r, err
	}
	var spec vmSpec
	if err := json.Unmarshal(raw, &spec); err != nil {
		return r, err
	}
	i := slices.Index(spec.CloudHypervisor, "--memory")
	if i < 0 || i+1 >= len(spec.CloudHypervisor) {
		return r, errors.New("spec without guest memory sizes")
	}
	for _, field := range strings.Split(spec.CloudHypervisor[i+1], ",") {
		key, value, _ := strings.Cut(field, "=")
		n, _ := strconv.ParseInt(strings.TrimSuffix(value, "M"), 10, 64)
		switch key {
		case "size":
			r.BootMemMiB = n
		case "hotplug_size":
			r.HotplugMemMiB = n
		}
	}
	if r.BootMemMiB <= 0 || r.HotplugMemMiB <= 0 {
		return r, errors.New("spec without guest memory sizes")
	}
	return r, nil
}

// adopt takes over the VMs a previous controller left running, so a
// controller restart does not end their jobs. A VM is adopted when its unit
// still runs and its record, or else its spec, is usable: it keeps its
// address and its guest image, gets its control socket back and counts for
// admission and memory like a VM this controller booted. What is not
// adopted, start removes.
func (p *chPool) adopt(ctx context.Context) {
	entries, err := os.ReadDir(p.cfg.ch.workDir)
	if err != nil {
		p.logger.Warn("listing the work dir to adopt VMs", "error", err)
		return
	}
	pattern := regexp.MustCompile(`^(` + regexp.QuoteMeta(p.cfg.name) + `-([0-9]+)-[0-9a-f]{8})\.json$`)
	now := time.Now()
	for _, e := range entries {
		m := pattern.FindStringSubmatch(e.Name())
		if m == nil {
			continue
		}
		runner := m[1]
		octet, _ := strconv.Atoi(m[2])
		addr := vmAddress{subnet: p.addrs.subnet, octet: octet}
		// An error counts as running, as everywhere: better to adopt a VM
		// that is gone than to stop one that runs a job.
		if active, err := p.vms.active(ctx, vmUnit(p.cfg.name, addr)); err == nil && !active {
			continue
		}
		r, err := readRecord(p.cfg.ch.workDir, runner)
		if err != nil {
			recordErr := err
			if r, err = recordFromSpec(p.cfg.ch.workDir, runner); err == nil {
				p.logger.Warn("adopting VM from its spec", "runner", runner, "record", recordErr)
			}
		}
		var vm *chVM
		if err == nil {
			vm, err = p.adoptVM(ctx, r, addr, now)
		}
		if err != nil {
			p.logger.Warn("VM not adopted; it will be stopped", "runner", runner, "error", err)
			continue
		}
		p.logger.Info("adopted running VM", "runner", runner, "org", vm.org, "unit", vm.unit, "age", now.Sub(vm.startedAt).Round(time.Second), "jitServed", vm.jitState == jitServed)
	}
}

func (p *chPool) adoptVM(ctx context.Context, r vmRecord, addr vmAddress, now time.Time) (*chVM, error) {
	runner := r.Runner
	vm := p.newVM(runner, addr, r.Org, r.StartedAt, r.BootMemMiB, r.HotplugMemMiB)
	vm.watchedFrom = now
	vm.completedAt = r.CompletedAt
	if r.JITServed {
		vm.jitState = jitServed
	} else {
		vm.jit = r.JITConfig
	}
	if actual, err := p.vms.memory(ctx, vm.dir); err == nil && actual > 0 {
		vm.mem.actualBytes = actual
	}
	p.mu.Lock()
	claimed := p.addrs.claim(addr)
	if claimed {
		p.running[runner] = vm
	}
	p.mu.Unlock()
	if !claimed {
		return nil, fmt.Errorf("address %s is taken or outside the pool", addr.ip())
	}
	if err := p.listenControl(vm); err != nil {
		p.mu.Lock()
		delete(p.running, runner)
		p.addrs.release(addr)
		p.mu.Unlock()
		return nil, fmt.Errorf("control socket: %w", err)
	}
	go serveControl(vm.ln, vm)
	return vm, nil
}

// bindScaleSets gives every adopted VM its scale set. A VM adopted from its
// spec has no organization: GitHub is asked which scale set knows its
// runner, and the answer goes into a record. A VM whose organization stays
// unknown, or is not configured any more, runs to its end and counts for no
// scale set. It returns the runner at every adopted address.
func (p *chPool) bindScaleSets(ctx context.Context, sets []*scaleSet) map[int]string {
	p.mu.Lock()
	vms := p.snapshot()
	p.mu.Unlock()
	adopted := map[int]string{}
	for _, vm := range vms {
		adopted[vm.addr.octet] = vm.runner
		org, found := vm.org, false
		if org == "" {
			for _, s := range sets {
				if s.client == nil {
					continue
				}
				lookupCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
				runner, err := s.client.GetRunnerByName(lookupCtx, vm.runner)
				cancel()
				if err != nil {
					p.logger.Warn("looking up the organization of an adopted VM", "runner", vm.runner, "org", s.org, "error", err)
				} else if runner != nil {
					org, found = s.org, true
					break
				}
			}
		}
		var set *scaleSet
		for _, s := range sets {
			if s.org == org {
				set = s
			}
		}
		p.mu.Lock()
		vm.mu.Lock()
		vm.org, vm.set = org, set
		if found {
			vm.saveRecordLocked()
		}
		vm.mu.Unlock()
		p.mu.Unlock()
		if set == nil {
			p.logger.Warn("adopted VM counts for no scale set; it runs to its end", "runner", vm.runner, "org", org)
		}
	}
	return adopted
}

// addGCRoot keeps the guest image of a VM alive for as long as the VM: a
// deploy replaces the guest manifest of new VMs, and the garbage collector
// must not take the image a running VM still reads through its shares.
func (p *chPool) addGCRoot(runner string) error {
	dir := p.cfg.ch.gcRootDir
	if dir == "" {
		return nil
	}
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	link := filepath.Join(dir, runner)
	if err := os.Remove(link); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return os.Symlink(p.cfg.ch.guestManifest, link)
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
