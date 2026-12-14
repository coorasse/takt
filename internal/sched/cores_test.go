package sched

import (
	"strings"
	"testing"
	"time"

	"takt.now/takt/internal/model"
)

func TestBusyReservationsAdmitMoreWhileTheCPUIsIdle(t *testing.T) {
	m := model.Machine{Name: "local", Cores: 24, MemTotalMB: 61440, MemAvailMB: 30000, Online: true}
	reserved := Usage{Cores: 31, MemMB: 32768, Jobs: 4}
	job := model.Job{ID: "j", Kind: "dashboard test"}
	n := model.Needs{Cores: 2, MemMB: 2048}

	m.CPUUsePct = 16
	if !MachineFitsNow(m, reserved, job, n, time.Now()) {
		t.Fatal("31 of 24 cores reserved at 16% CPU should still take a 2-core job")
	}
	if got := explainRefusal(m, Usage{Cores: 31, MemMB: 32768, Jobs: 4}, job, n, time.Now()); got != "" {
		t.Fatalf("refusal %q for a job that fits", got)
	}

	m.CPUUsePct = 84
	if MachineFitsNow(m, reserved, job, n, time.Now()) {
		t.Fatal("a machine 84% busy took a job that would push it past 85%")
	}
	if got := explainRefusal(m, Usage{Cores: 31, MemMB: 32768, Jobs: 4}, job, model.Needs{Cores: 2, MemMB: 2048}, time.Now()); !strings.Contains(got, "0 of 24 cores free, needs 1") {
		t.Fatalf("refusal %q", got)
	}

	m.CPUUsePct = 5
	if MachineFitsNow(m, Usage{Cores: 47}, job, n, time.Now()) {
		t.Fatal("reservations went past 2x the machine's cores")
	}
	// Jobs placed this round count before the CPU reading shows them.
	m.CPUUsePct = 30
	if MachineFitsNow(m, Usage{Cores: 40, fresh: 12}, job, model.Needs{Cores: 2, MemMB: 2048}, time.Now()) {
		t.Fatal("a round placed 14 cores on 24 at 30% CPU and kept going")
	}
}

func TestLearnedCoresFollowTheAverageNotTheBurst(t *testing.T) {
	hist := map[string]model.HistoryStats{"system\x00flow": {Kind: "system", Machine: "gpubox", Samples: 6, SizeRuns: 6, PeakMemMB: 9000, P95AvgCores: 1.2}}
	n := EffectiveNeeds(model.Job{Kind: "system", Needs: model.Needs{Cores: 4, MemMB: 9216}}, hist)
	if n.Cores != 2 {
		t.Fatalf("got %d cores, want 2 (1.2 average + 25%%, rounded up)", n.Cores)
	}
}

func TestAsksNoMachineWillEverHaveAreRefused(t *testing.T) {
	machines := []model.Machine{
		{Name: "workstation", Cores: 24, MemTotalMB: 61669, Features: []string{"linux"}},
		{Name: "gpubox", Cores: 12, MemTotalMB: 31736, Features: []string{"linux", "gpu"}},
		{Name: "build-mac", OS: "darwin", Cores: 10, MemTotalMB: 16384, Features: []string{"darwin"}},
	}
	job := func(mb int, feats ...string) model.Job {
		return model.Job{Needs: model.Needs{MemMB: mb, Features: feats}}
	}
	// workstation: 61669 less the 2 GB headroom admission keeps free.
	if why := RefuseOversized(machines, job(65536)); !strings.Contains(why, "64 GB asked") || !strings.Contains(why, "58 GB on workstation") || !strings.Contains(why, "at most 59621M") || !strings.Contains(why, "less the 2 GB Takt kept free for the system") {
		t.Fatalf("64G: %q", why)
	}
	if why := RefuseOversized(machines, job(58000)); why != "" {
		t.Fatalf("58G fits workstation: %q", why)
	}
	// Only gpubox has a GPU: 31736 less 1586.
	if why := RefuseOversized(machines, job(31000, "gpu")); !strings.Contains(why, "on gpubox") {
		t.Fatalf("31000M gpu: %q", why)
	}
	if why := RefuseOversized(machines, job(0)); why != "" {
		t.Fatalf("unsized: %q", why)
	}
	if why := RefuseOversized(machines, job(65536, "windows")); why != "" {
		t.Fatalf("no machine can run it at all is another error: %q", why)
	}
}

// A small cloud VM: the dashboard shows 0 of 3.7 GB reserved, and the
// refusal counts as placement does (its RAM less the 512 MB headroom), says
// that is what binds, and how much is free right now. It once said "the
// most is 1.7 GB ... ask for at most 1G", by a reserve nothing else used.
func TestARefusalUsesThePlacementsMemoryAccounting(t *testing.T) {
	vm := model.Machine{Name: "cloud-vm", Online: true, Cores: 2, MemTotalMB: 3789, MemAvailMB: 3300, Features: []string{"linux"}}
	j := model.Job{Needs: model.Needs{MemMB: 4096}}
	why := RefuseOversized([]model.Machine{vm}, j)
	for _, want := range []string{"4 GB asked", "the most one job gets is 3.2 GB on cloud-vm", "its 3.7 GB of RAM less the 512 MB Takt kept free for the system", "right now 3.2 GB of it is free", "at most 3277M"} {
		if !strings.Contains(why, want) {
			t.Fatalf("missing %q in %q", want, why)
		}
	}
	// What it names fits, now and on an idle VM.
	ok := model.Job{Needs: model.Needs{Cores: 1, MemMB: 3277}}
	if RefuseOversized([]model.Machine{vm}, ok) != "" {
		t.Fatal("refused what it said to ask for")
	}
	idle := vm
	idle.MemAvailMB = vm.MemTotalMB
	if r := Refuse(idle, Usage{}, ok, ok.Needs, time.Now()); r != (Refusal{}) {
		t.Fatalf("the most it named doesn't fit an idle VM: %s", r)
	}
	// Interactive mode keeps 4 GB: that binds, and says so.
	on := true
	big := model.Machine{Name: "laptop", Cores: 8, MemTotalMB: 16384, Interactive: &on, Features: []string{"linux"}}
	if why := RefuseOversized([]model.Machine{big}, model.Job{Needs: model.Needs{MemMB: 14000}}); !strings.Contains(why, "less the 4 GB Takt kept free for interactive use") || !strings.Contains(why, "12 GB on laptop") {
		t.Fatalf("interactive: %q", why)
	}
}

func TestStockMacTakesNoJobsUntilTartVMs(t *testing.T) {
	mac := model.Machine{Name: "build-mac", OS: "darwin", Online: true, Cores: 10, MemTotalMB: 16384, MemAvailMB: 14000, Features: []string{"darwin", "ruby"}}
	job := model.Job{Needs: model.Needs{Cores: 1, MemMB: 512}}
	if MachineFitsStatic(mac, job, job.Needs, time.Now()) {
		t.Fatal("a stock Mac took a host job")
	}
	if why := explainRefusal(mac, Usage{}, job, job.Needs, time.Now()); !strings.Contains(why, "its macOS VM is getting ready") {
		t.Fatalf("reason %q", why)
	}
}

func TestAMacWithVMsTakesOnlyMacJobsTwoAtATime(t *testing.T) {
	mac := model.Machine{Name: "build-mac", OS: "darwin", Online: true, Cores: 10, MemTotalMB: 16384, MemAvailMB: 12000, Features: []string{"darwin", "arm64", "macos-vm", "macos-vm-xcode"}}
	ios := model.Job{Needs: model.Needs{Cores: 4, MemMB: 4096, Features: []string{"darwin", "xcode", "ios-simulator"}}}
	linux := model.Job{Needs: model.Needs{Cores: 1, MemMB: 512}}
	if !MachineFitsNow(mac, Usage{}, ios, ios.Needs, time.Now()) {
		t.Fatalf("an Xcode job didn't fit a Mac with VMs: %s", explainRefusal(mac, Usage{}, ios, ios.Needs, time.Now()))
	}
	if MachineFitsStatic(mac, linux, linux.Needs, time.Now()) {
		t.Fatal("a Linux host job landed on the Mac instead of its Linux VM")
	}
	if MachineFitsNow(mac, Usage{Jobs: 2, MacJobs: 2, Cores: 4, MemMB: 8192}, ios, ios.Needs, time.Now()) {
		t.Fatal("a third macOS VM started")
	}
	base := mac
	base.Features = []string{"darwin", "arm64", "macos-vm"} // no Xcode image yet
	clippy := model.Job{Needs: model.Needs{Cores: 4, MemMB: 4096, Features: []string{"darwin"}}}
	if !MachineFitsStatic(base, clippy, clippy.Needs, time.Now()) {
		t.Fatal("a plain macOS job waited for the Xcode image")
	}
	if MachineFitsStatic(base, ios, ios.Needs, time.Now()) {
		t.Fatal("an Xcode job landed where only the base image is")
	}
}

func TestAMacRunsContainerJobsInItsLinuxVM(t *testing.T) {
	mac := model.Machine{Name: "build-mac", OS: "darwin", Arch: "arm64", Online: true, Cores: 10, MemTotalMB: 16384, MemAvailMB: 14000,
		Features: []string{"darwin", "arm64", "linux-vm", "docker"},
		Docker:   &model.DockerEngine{Platform: "linux/arm64", CPUs: 6, MemMB: 8192, Compose: true}}
	box := model.Job{Container: &model.Container{Image: "alpine:3.20"}, Needs: model.Needs{Cores: 2, MemMB: 2048}}
	if WaitsForVMs(mac) {
		t.Fatal("a Mac with its Linux VM still waits")
	}
	if !MachineFitsNow(mac, Usage{Jobs: 2, MacJobs: 2}, box, box.Needs, time.Now()) {
		t.Fatalf("a container job didn't fit the Linux VM: %s", explainRefusal(mac, Usage{Jobs: 2, MacJobs: 2}, box, box.Needs, time.Now()))
	}
	// Reserved against the VM's 8 GB, not the Mac's 16.
	big := model.Job{Container: &model.Container{Image: "alpine:3.20"}, Needs: model.Needs{Cores: 2, MemMB: 12288}}
	if MachineFitsStatic(mac, big, big.Needs, time.Now()) {
		t.Fatal("a 12 GB container job fit an 8 GB VM")
	}
	host := model.Job{Needs: model.Needs{Cores: 1, MemMB: 512}}
	if MachineFitsStatic(mac, host, host.Needs, time.Now()) {
		t.Fatal("a host job landed on the stock Mac")
	}
	xcode := model.Job{Needs: model.Needs{Cores: 2, MemMB: 4096, Features: []string{"darwin"}}}
	if MachineFitsStatic(mac, xcode, xcode.Needs, time.Now()) {
		t.Fatal("a macOS job landed before the macOS image is here")
	}
}

func TestALearnedSizeBooksTheMachineButTheJobRunsOnTheCoresItAsked(t *testing.T) {
	now := time.Now()
	m := model.Machine{Name: "tower", Cores: 32, MemTotalMB: 94208, MemAvailMB: 80000, Online: true, Features: []string{"linux"}}
	// Its last runs kept 4 cores busy on average: the time it loads a
	// database and boots counts in that average.
	hist := map[string]model.HistoryStats{"unit": {Kind: "unit", SizeRuns: 5, PeakMemMB: 4000, P95MemMB: 4000, P95AvgCores: 4}}
	j := model.Job{ID: "j", Kind: "unit", State: model.StateQueued, SnapshotRef: "s", CreatedAt: now,
		Needs: model.Needs{Cores: 16, MemMB: 8192}}

	if n := EffectiveNeeds(j, hist); n.Cores >= 16 {
		t.Fatalf("booked %d cores, want the learned size", n.Cores)
	}
	acts := Plan(Snapshot{Now: now, Machines: []model.Machine{m}, Queued: []model.Job{j}, History: hist})
	if len(acts) != 1 || acts[0].Kind != ActionStart || acts[0].GrantedCores != 16 {
		t.Fatalf("got %+v, want it started on the 16 cores it asked for", acts)
	}
}
