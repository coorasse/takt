package sched

import (
	"fmt"
	"math"
	"slices"
	"sort"
	"time"

	"takt.now/takt/internal/model"
)

const (
	DefaultMemHeadroomMB = 2048 // Keep 2 GB real MemAvailable floor for OS/desktop/agents.
	MaxMemPSI            = 10.0 // Linux PSI some avg10 threshold, outside Takt's job slices.
)

// Snapshot is the immutable state evaluated by the pure scheduler.
type Snapshot struct {
	Now      time.Time
	Machines []model.Machine
	Running  []model.Job
	Queued   []model.Job
	History  map[string]model.HistoryStats
	// WakeGaveUp names asleep machines Takt has been waking for longer than
	// the wake deadline: jobs stop waiting for them and overcommit instead.
	WakeGaveUp map[string]bool
	// WarmImages maps a registry repository to the machines that hold its
	// newest build (model.Job.BuiltImageRepo), from the images table.
	WarmImages map[string]map[string]bool
}

type ActionKind string

const (
	ActionStart ActionKind = "start"
	// ActionWait holds a job for a machine Takt wakes, because the only
	// awake machine it fits on would have to overcommit its cores; or it
	// says why a job waits for a machine kept for a large job (Reason).
	ActionWait   ActionKind = "wait"
	ActionCancel ActionKind = "cancel"
)

type Action struct {
	Kind         ActionKind
	JobID        string
	Machine      string
	GrantedCores int // Elastic core grant (<= asked cores); 0 means EffectiveNeeds.Cores
	ClampMemMB   int // Set when the job asked more memory than any eligible machine can give
	ClampNote    string
	Reason       string // a wait's why; a start's note when it runs in a VM a native machine wouldn't need
}

// DefaultMemMB sizes a job that asked for nothing and has no history; MinLearnedMemMB
// is the least a learned size goes to, so a run of tiny jobs never strands a real one.
const (
	DefaultMemMB    = 2048
	MinLearnedMemMB = 1024
)

// fmtOf words what is left of a total: "0 of 8 GB", "4 GB of 32 GB".
func fmtOf(free, total int) string {
	if free <= 0 {
		return "0 of " + fmtGB(total)
	}
	return fmtGB(free) + " of " + fmtGB(total)
}

// fmtGB writes megabytes as gigabytes for people: "31 GB", "1.5 GB", "512 MB".
func fmtGB(mb int) string {
	switch {
	case mb < 1024:
		return fmt.Sprintf("%d MB", mb)
	case mb < 10*1024 && mb%1024 != 0:
		return fmt.Sprintf("%.1f GB", float64(mb)/1024)
	default:
		return fmt.Sprintf("%.0f GB", float64(mb)/1024)
	}
}

// InteractiveMemMB is the memory Takt keeps unbooked, and free, on a machine
// in Interactive mode, for the person using it.
const InteractiveMemMB = 4096

// InteractiveCores is how many of m's cores Takt keeps unbooked for the person
// using it in Interactive mode: 2, or 1 on a machine with 4 cores or fewer, and
// never all of them.
func InteractiveCores(m model.Machine) int {
	if !m.InteractiveMode() {
		return 0
	}
	c := m.Cores
	r := 2
	if c <= 4 {
		r = 1
	}
	if r >= c {
		r = c - 1
	}
	return max(r, 0)
}

// InteractiveMem is the memory Takt keeps unbooked on m for its person, or 0.
func InteractiveMem(m model.Machine) int {
	if !m.InteractiveMode() {
		return 0
	}
	return InteractiveMemMB
}

// bookableCores are the cores jobs may reserve on m: all of them, less what
// Interactive mode keeps for the person at it.
func bookableCores(m model.Machine) int {
	return m.Cores - InteractiveCores(m)
}

// bookableMemMB is the memory jobs may reserve on m, less Interactive mode's.
func bookableMemMB(m model.Machine) int {
	return m.MemTotalMB - InteractiveMem(m)
}

func memHeadroomMB(m model.Machine) int {
	if m.InteractiveMode() {
		// Interactive mode keeps this much really free, not only unbooked.
		return InteractiveMemMB
	}
	if m.MemTotalMB > 0 {
		prop := m.MemTotalMB / 20 // 5% of total RAM
		if prop < 512 {
			prop = 512
		}
		if prop > DefaultMemHeadroomMB {
			prop = DefaultMemHeadroomMB
		}
		return prop
	}
	return DefaultMemHeadroomMB
}

// SinceClock writes when something happened for "since ...": the time
// today, and the day as well when it was earlier.
func SinceClock(t, now time.Time) string {
	t, now = t.Local(), now.Local()
	y, mo, d := now.Date()
	today := time.Date(y, mo, d, 0, 0, 0, 0, now.Location())
	switch {
	case !t.Before(today):
		return t.Format("15:04")
	case !t.Before(today.AddDate(0, 0, -1)):
		return "yesterday " + t.Format("15:04")
	default:
		return t.Format("2 Jan 15:04")
	}
}

// EffectiveNeeds combines declared needs with learned peak RAM from history.
// LearnedNeeds aggregates measured p95 RAM + CPU history for (project, kind) across machines.
func LearnedNeeds(j model.Job, history map[string]model.HistoryStats) (learnedMemMB, learnedCores, samples, maxMemMB int) {
	if j.Kind == "" || len(history) == 0 {
		return 0, 0, 0, 0
	}
	var p95Mem, failedPeak, capKill int
	var p95AvgCores float64
	for _, h := range history {
		if h.Kind != j.Kind {
			continue
		}
		if j.Project != "" && h.Project != "" && h.Project != j.Project {
			continue
		}
		samples += h.SizeRuns
		if h.PeakMemMB > maxMemMB {
			maxMemMB = h.PeakMemMB
		}
		m := h.P95MemMB
		if m <= 0 {
			m = h.PeakMemMB
		}
		if m > p95Mem {
			p95Mem = m
		}
		if h.P95AvgCores > p95AvgCores {
			p95AvgCores = h.P95AvgCores
		}
		if h.FailedPeakMB > failedPeak {
			failedPeak = h.FailedPeakMB
		}
		capKill = max(capKill, h.CapKillMB)
	}
	baseMem := p95Mem
	if maxMemMB > baseMem {
		baseMem = maxMemMB
	}
	// A failed run raises the size when it used more than the passing
	// runs, but may have stopped before the real work (a missing
	// database): alone it never sizes a job below the default.
	if failedPeak > baseMem && (baseMem > 0 || withMemMargin(failedPeak) > DefaultMemMB) {
		baseMem = failedPeak
		maxMemMB = failedPeak
	}
	if baseMem > 0 {
		learnedMemMB = withMemMargin(baseMem)
	}
	// A run killed at its cap peaked at the cap, not at what it needed:
	// when that is the most any run reached, the next one gets the step a
	// retry after a cap kill gets (handleMemoryCapOOM), not the cap again
	// with a small margin.
	if capKill > 0 && capKill >= baseMem {
		learnedMemMB = max(learnedMemMB, CapKillStep(capKill))
	}
	if p95AvgCores > 0 {
		// Cores are a weight, not a cap: a burst above this slows neighbours
		// for a moment and kills nothing, so reserve the average plus 25%.
		learnedCores = int(p95AvgCores*1.25 + 0.99)
		if learnedCores < 1 {
			learnedCores = 1
		}
	}
	return learnedMemMB, learnedCores, samples, maxMemMB
}

// MinSimilarRuns is how many runs of a project's similar jobs it takes to
// size a job by them.
const MinSimilarRuns = 2

// SimilarNeeds sizes a job whose name has no history from its project's
// other jobs of the same family (Job.Family: the same command and
// features), where names vary per run ("app: test <files>"). It is
// conservative: the 90th percentile of what those jobs needed, with the
// margin a learned size gets, and never below the default. runs is how
// many runs it drew on, 0 when there were too few to say.
func SimilarNeeds(j model.Job, history map[string]model.HistoryStats) (memMB, cores, runs int) {
	if j.Family == "" || j.Project == "" {
		return 0, 0, 0
	}
	var mems, avgCores []float64
	for _, h := range history {
		if h.Family != j.Family || h.Project != j.Project || h.Kind == j.Kind || h.SizeRuns == 0 {
			continue
		}
		runs += h.SizeRuns
		if m := max(h.PeakMemMB, h.P95MemMB); m > 0 {
			mems = append(mems, float64(m))
		}
		if h.P95AvgCores > 0 {
			avgCores = append(avgCores, h.P95AvgCores)
		}
	}
	if runs < MinSimilarRuns || len(mems) == 0 {
		return 0, 0, 0
	}
	sort.Float64s(mems)
	memMB = max(withMemMargin(int(percentile(mems, 0.90))), DefaultMemMB)
	if len(avgCores) > 0 {
		sort.Float64s(avgCores)
		cores = max(int(percentile(avgCores, 0.90)*1.25+0.99), 1)
	}
	return memMB, cores, runs
}

// percentile is the p-th of sorted, interpolated.
func percentile(sorted []float64, p float64) float64 {
	if len(sorted) == 0 {
		return 0
	}
	k := float64(len(sorted)-1) * p
	f := int(k)
	if f+1 >= len(sorted) {
		return sorted[len(sorted)-1]
	}
	return sorted[f] + (sorted[f+1]-sorted[f])*(k-float64(f))
}

// SizeOrigin says where an unsized job's memory comes from, for its result
// line: its own runs, or its project's similar jobs. "" when it asked for
// its memory itself, and when it has the default for want of runs: a first
// `echo hello` ended "(default size: no runs of this job or similar ones
// yet)", which explained a size nobody asked about.
func SizeOrigin(j model.Job, history map[string]model.HistoryStats) string {
	if j.Needs.MemMB > 0 {
		return ""
	}
	if learned, _, samples, _ := LearnedNeeds(j, history); learned > 0 {
		if samples == 1 {
			return "sized from its last run"
		}
		return fmt.Sprintf("sized from its last %d runs", samples)
	}
	if _, _, runs := SimilarNeeds(j, history); runs > 0 {
		return fmt.Sprintf("sized from %d runs of similar %s jobs", runs, j.Family)
	}
	return ""
}

// CapKillStep is the memory a job killed at its cap of capMB gets next:
// 1.5 times the cap, rounded up to 512 MB.
func CapKillStep(capMB int) int {
	return max(((capMB*3/2+511)/512)*512, capMB+512)
}

// withMemMargin is a measured peak as a size: never below the peak plus
// 25%, rounded up to 512 MB, at least MinLearnedMemMB.
func withMemMargin(peakMB int) int {
	return max(((int(float64(peakMB)*1.25)+511)/512)*512, MinLearnedMemMB)
}

// EffectiveNeeds returns the admission sizing for j:
//   - When --mem or --cores are omitted (<= 0), sizes from history (p95 + margin) or DefaultMemMB (2 GB) / 1 core.
//   - When history has >= 3 runs and measured peak is well below an over-asked --mem, admission reserves
//     the learned memory so idle RAM gets used (while the worker cgroup cap keeps max(asked, learned)).
//   - When history shows a higher peak than asked, bumps admission RAM up so we don't OOM.
func EffectiveNeeds(j model.Job, history map[string]model.HistoryStats) model.Needs {
	n := j.Needs
	learnedMem, learnedCores, samples, maxMem := LearnedNeeds(j, history)
	if (n.MemMB <= 0 && learnedMem == 0) || (n.Cores <= 0 && learnedCores == 0) {
		// Nothing of its own to go by: its project's similar jobs.
		if simMem, simCores, _ := SimilarNeeds(j, history); simMem > 0 {
			if n.MemMB <= 0 && learnedMem == 0 {
				n.MemMB = simMem
			}
			if n.Cores <= 0 && learnedCores == 0 && simCores > 0 {
				n.Cores = simCores
			}
		}
	}
	if n.Cores <= 0 {
		if learnedCores > 0 {
			n.Cores = learnedCores
		} else {
			n.Cores = 1
		}
	} else if learnedCores > 0 && ((samples >= 1 && n.Cores > learnedCores*2) || (samples >= 3 && learnedCores < n.Cores)) {
		n.Cores = learnedCores
	} else if learnedCores > n.Cores && samples >= 1 {
		// CPU is a weight, not a cap, so a job can use more than it asked:
		// reserve what it really uses, or the machine is overcommitted unseen.
		n.Cores = learnedCores
	}
	if n.MemMB <= 0 {
		if learnedMem > 0 {
			n.MemMB = learnedMem
		} else {
			n.MemMB = DefaultMemMB
		}
	} else if learnedMem > 0 && ((samples >= 1 && n.MemMB > learnedMem*2) || (samples >= 3 && learnedMem < n.MemMB)) {
		// Use learned size for admission when ask exceeds learned p95 by >2x (or >=3 runs)
		// so blanket over-asks don't strand free RAM; worker cgroup cap stays at the asked limit.
		n.MemMB = learnedMem
	} else if maxMem > 0 && maxMem >= n.MemMB {
		// A run used all it asked or more: it was at its cap (a run with
		// processes killed there is recorded at it), so give it the margin
		// above that, not the same cap again.
		n.MemMB = max(learnedMem, maxMem)
	}
	// A Windows VM holds the memory it is started with, which is what the
	// job asked and at least what Windows 11 needs; history can't size it
	// (the worker measures the job's runner, not the VM, so it learns next
	// to nothing).
	if IsWindowsVMJob(j) {
		n.MemMB = max(j.Needs.MemMB, MinWindowsVMMemMB)
		n.Cores = max(n.Cores, MinWindowsVMCores)
	}
	// Sidecars run beside the job and count toward what it holds.
	if side := SidecarMemMB(j, history); side > 0 {
		n.SidecarMemMB = side
		n.MemMB += side
	}
	if j.MemClampMB > 0 && n.MemMB > j.MemClampMB {
		n.MemMB = j.MemClampMB
		if n.SidecarMemMB > n.MemMB/2 {
			n.SidecarMemMB = n.MemMB / 2
		}
	}
	return n
}

// OverAskHint returns a plain-English suggestion when a job asks far more RAM than history shows.
func OverAskHint(j model.Job, history map[string]model.HistoryStats) string {
	if j.Needs.MemMB <= 0 || IsWindowsVMJob(j) { // a VM's use isn't measured
		return ""
	}
	learnedMem, _, samples, maxMem := LearnedNeeds(j, history)
	if samples < 3 || maxMem <= 0 || learnedMem <= 0 {
		return ""
	}
	if j.Needs.MemMB >= maxMem*2 && (j.Needs.MemMB-learnedMem) >= 2048 {
		suggestG := max((learnedMem+1023)/1024, 1)
		omit := fmt.Sprintf("or omit --mem: Takt reserves %s", fmtGB(learnedMem))
		// A run killed at its cap peaked at the cap: that is no measure of
		// what the job needs, only that it needs more.
		if capKill := capKillOf(j, history); capKill > 0 && capKill >= maxMem {
			return fmt.Sprintf("a run of this job was stopped at its %s memory cap, so it needs more than that; ask --mem %dG (%s)", fmtGB(capKill), suggestG, omit)
		}
		return fmt.Sprintf("this job peaked at %.1fG over the last %d runs; ask --mem %dG (%s)", float64(maxMem)/1024.0, samples, suggestG, omit)
	}
	return ""
}

// capKillOf is the highest memory cap a run of j's kind was killed at, 0
// when none was.
func capKillOf(j model.Job, history map[string]model.HistoryStats) int {
	most := 0
	for _, h := range history {
		if h.Kind == j.Kind && (j.Project == "" || h.Project == "" || h.Project == j.Project) {
			most = max(most, h.CapKillMB)
		}
	}
	return most
}

// spreadScore is the share of m's cores and memory still free after placing
// a job there. The fitting machine with the most left wins, so work spreads
// across the fleet instead of piling onto the biggest machine.
func spreadScore(m model.Machine, u Usage, cores, memMB int) float64 {
	score := 0.0
	if c := m.Cores; c > 0 {
		busy := float64(u.Cores)
		// Real use counts when it's higher than the reservations, plus what
		// this round placed after the last reading.
		if real := m.CPUUsePct/100*float64(c) + float64(u.fresh); real > busy {
			busy = real
		}
		// What Interactive mode keeps for the person counts as busy.
		score += (float64(bookableCores(m)) - busy - float64(cores)) / float64(c)
	}
	if m.MemTotalMB > 0 {
		free := m.MemTotalMB - u.MemMB
		if m.MemAvailMB > 0 && m.MemAvailMB < free {
			free = m.MemAvailMB
		}
		score += float64(free-memMB) / float64(m.MemTotalMB)
	}
	return score
}

// overcommits says whether placing cores on m reserves past its physical cores.
func overcommits(m model.Machine, u Usage, cores int) bool {
	return m.Cores > 0 && u.Cores+cores > bookableCores(m)
}

// isLocal says whether m is the coordinator's own machine, where people work.
func isLocal(m model.Machine) bool { return m.Coordinator }

// WakeableForWork says whether m is asleep (or dozed off after a network
// wake, or turned off: Wake-on-LAN may power it on if its firmware allows)
// and Takt may wake it for work by itself: auto-sleep is on, it can
// be woken and put back to sleep, nobody paused it, and it hasn't missed
// model.MaxWakeTries wakes in a row.
func WakeableForWork(m model.Machine) bool {
	asleep := m.Asleep() || (!m.Online && !m.WaitingForLogin())
	return asleep && m.AutoSleep && m.Power.Ready() && !m.Paused() && !m.WontWake() && !m.LidClosed
}

// LidClosedState words a machine whose lid was closed: "asleep since
// 14:05 (lid closed); it takes jobs once its lid opens".
func LidClosedState(m model.Machine, now time.Time) string {
	return "asleep since " + SinceClock(m.AsleepSince, now) + " (lid closed); it takes jobs once its lid opens"
}

// OffState words a machine whose system shut down: "off since 14:05".
func OffState(m model.Machine, now time.Time) string {
	return "off since " + SinceClock(m.ShutDownAt, now)
}

// awakeAs is m as it will be once woken: online, idle, with no stale live readings.
func awakeAs(m model.Machine) model.Machine {
	m.Online, m.AsleepSince = true, time.Time{}
	m.CPUUsePct, m.MemAvailMB, m.MemPSI = 0, 0, 0
	return m
}

// runCores is how many cores a placed job runs on: those it was granted. A
// learned size below what the job asked books the machine for what the job
// really keeps busy, but CPU is a weight, not a cap: the job still runs on
// the cores it asked for. Only an elastic grant, made because no machine has
// the room now, runs it on fewer.
func runCores(j model.Job, granted int, elastic bool) int {
	if !elastic && j.Needs.Cores > granted {
		return j.Needs.Cores
	}
	return granted
}

// Plan computes the next batch of scheduling actions from an immutable snapshot.
func Plan(snap Snapshot) []Action {
	now := snap.Now
	if now.IsZero() {
		now = time.Now()
	}

	machines := make(map[string]model.Machine, len(snap.Machines))
	for _, m := range snap.Machines {
		machines[m.Name] = m
	}
	used := UsageOf(snap.Machines, snap.Running, snap.History)
	// What jobs held this round for a machine being woken will take on it.
	waking := map[string]Usage{}
	// Queue order: priority, aged (see queuePriority), then age.
	queued := append([]model.Job(nil), snap.Queued...)
	sort.SliceStable(queued, func(i, j int) bool {
		pi, pj := queuePriority(queued[i], now), queuePriority(queued[j], now)
		if pi != pj {
			return pi > pj
		}
		return queued[i].CreatedAt.Before(queued[j].CreatedAt)
	})

	var actions []Action
	for _, j := range queued {
		if j.State != model.StateQueued {
			continue
		}
		n, clampNote := ClampNeeds(snap.Machines, used, j, EffectiveNeeds(j, snap.History), now)

		// 1. Every machine that takes the job now: its asked cores first,
		// then an elastic grant of at least half of them.
		type cand struct {
			m            model.Machine
			grantedCores int
			elastic      bool // fewer cores than it needs, as only that fits now
		}
		var candidates []cand
		for _, m := range snap.Machines {
			if MachineFitsNow(m, used[m.Name], j, n, now) {
				candidates = append(candidates, cand{m: m, grantedCores: n.Cores})
			}
		}
		if len(candidates) == 0 && n.Cores > 1 {
			minCores := (n.Cores + 1) / 2
			for _, m := range snap.Machines {
				freeCores := bookableCores(m) - used[m.Name].Cores
				if freeCores < minCores {
					continue
				}
				elastic := n
				elastic.Cores = min(freeCores, n.Cores)
				if MachineFitsNow(m, used[m.Name], j, elastic, now) {
					candidates = append(candidates, cand{m: m, grantedCores: elastic.Cores, elastic: true})
				}
			}
		}
		if len(candidates) == 0 {
			// Waits. An asleep machine it fits on is woken by the coordinator.
			if w := wakeFor(snap, j, n, waking, now); w != "" && !j.Here {
				waking[w] = waking[w].add(machines[w], j, n, n.Cores)
				actions = append(actions, Action{Kind: ActionWait, JobID: j.ID, Machine: w, Reason: "waking " + w + " (no awake machine has room)"})
			}
			continue
		}

		// 2. Spread: a machine that needn't overcommit, then one that runs
		// the job without a VM (a Linux machine's own Docker over a Mac's
		// Linux VM or a Windows machine's WSL 2, a Windows machine over a
		// Windows VM: no boot, no share of a host held for the VM), then
		// the most free capacity left after the job, then not the
		// coordinator's own machine, then one that already holds the
		// project's newest image (it neither pulls nor builds it).
		// Preferring native never makes a job wait or overcommit: a VM
		// host with room now takes it.
		warm := snap.WarmImages[j.BuiltImageRepo()]
		// A job shorter than building its image takes (a test suite of a
		// minute, against minutes of apt and bundle on a machine without
		// the image) goes where the image is ready before anything else.
		short := len(warm) > 0 && shorterThanABuild(j, snap.History)
		better := func(a, b cand) bool {
			ao, bo := overcommits(a.m, used[a.m.Name], a.grantedCores), overcommits(b.m, used[b.m.Name], b.grantedCores)
			if ao != bo {
				return !ao
			}
			if aw, bw := warm[a.m.Name], warm[b.m.Name]; short && aw != bw {
				return aw
			}
			if av, bv := inAvoidableVM(a.m, j), inAvoidableVM(b.m, j); av != bv {
				return !av
			}
			as := math.Round(100 * spreadScore(a.m, used[a.m.Name], a.grantedCores, n.MemMB))
			bs := math.Round(100 * spreadScore(b.m, used[b.m.Name], b.grantedCores, n.MemMB))
			if as != bs {
				return as > bs
			}
			if al, bl := isLocal(a.m), isLocal(b.m); al != bl {
				return !al
			}
			if aw, bw := warm[a.m.Name], warm[b.m.Name]; aw != bw {
				return aw
			}
			return a.m.Name < b.m.Name
		}
		best := candidates[0]
		for _, c := range candidates[1:] {
			if better(c, best) {
				best = c
			}
		}

		// 3. A short job whose only room now is on machines without its
		// image waits a while for one that has it: building the image
		// would take longer than waiting, and longer than the job. It
		// waits no longer than a build would take, then builds.
		if short && !warm[best.m.Name] {
			// One with the image that would overcommit its cores still
			// beats a build: CPU is a weight.
			found := false
			for _, c := range candidates {
				if warm[c.m.Name] && (!found || better(c, best)) {
					best, found = c, true
				}
			}
		}
		if short && !j.Here && !warm[best.m.Name] && now.Sub(j.CreatedAt) < ImageBuildWait {
			if w := warmBusyMachine(snap.Machines, j, n, warm, now); w != "" {
				actions = append(actions, Action{Kind: ActionWait, JobID: j.ID,
					Reason: fmt.Sprintf("waits up to %s for %s, which has its image ready: building it on %s would take longer than the job runs", fmtWait(ImageBuildWait), w, best.m.Name)})
				continue
			}
		}

		// 4. Overcommitting an awake machine while one that fits outright
		// sleeps: wake that one and hold the job for it, until the wake
		// deadline passes. A --here job runs here and never waits for it.
		if !j.Here && overcommits(best.m, used[best.m.Name], best.grantedCores) {
			if w := wakeFor(snap, j, n, waking, now); w != "" {
				waking[w] = waking[w].add(machines[w], j, n, n.Cores)
				actions = append(actions, Action{
					Kind:    ActionWait,
					JobID:   j.ID,
					Machine: w,
					Reason:  fmt.Sprintf("waking %s (fits without overcommitting %s)", w, best.m.Name),
				})
				continue
			}
		}

		start := Action{
			Kind:         ActionStart,
			JobID:        j.ID,
			Machine:      best.m.Name,
			GrantedCores: runCores(j, best.grantedCores, best.elastic),
		}
		if clampNote != "" {
			start.ClampMemMB = n.MemMB
			start.ClampNote = clampNote
		}
		// In a VM while a native machine is in the fleet: say why.
		nativeOvercommits := slices.ContainsFunc(candidates, func(c cand) bool { return !inAvoidableVM(c.m, j) })
		start.Reason = vmPlacementNote(snap.Machines, best.m, j, n, nativeOvercommits, now)
		actions = append(actions, start)
		// Account for the reservation now so later placements this round see it.
		u := used[best.m.Name].add(best.m, j, n, best.grantedCores)
		u.fresh += best.grantedCores
		used[best.m.Name] = u
	}

	return actions
}

// AgeAfter is how long a P2 or P3 job waits before it is queued one class
// higher, so a steady stream of checks can't hold exploration back forever.
const AgeAfter = 30 * time.Minute

// queuePriority is the class j queues in: its own, or one higher once a
// P2 or P3 job has waited AgeAfter. P1 never ages into P0, which is kept
// for landing.
func queuePriority(j model.Job, now time.Time) model.Priority {
	if j.Priority < model.PriorityCheck && !j.CreatedAt.IsZero() && now.Sub(j.CreatedAt) >= AgeAfter {
		return j.Priority + 1
	}
	return j.Priority
}

// wakeFor picks an asleep machine Takt may wake that takes j without
// overcommitting, counting jobs already held for it this round, or "".
// Ties go to the one with the most room left.
func wakeFor(snap Snapshot, j model.Job, n model.Needs, waking map[string]Usage, now time.Time) string {
	pick, pickScore := "", 0.0
	for _, m := range snap.Machines {
		if !WakeableForWork(m) || snap.WakeGaveUp[m.Name] {
			continue
		}
		awake, u := awakeAs(m), waking[m.Name]
		if overcommits(awake, u, n.Cores) || !MachineFitsNow(awake, u, j, n, now) {
			continue
		}
		if sc := spreadScore(awake, u, n.Cores, n.MemMB); pick == "" || sc > pickScore {
			pick, pickScore = m.Name, sc
		}
	}
	return pick
}

// GroupFailFast returns Cancel actions for the active siblings of a failed
// job: a group fails as one, so nothing keeps running for a result that
// can no longer pass.
func GroupFailFast(failed model.Job, active []model.Job) []Action {
	if failed.GroupID == "" {
		return nil
	}
	var actions []Action
	for _, j := range active {
		if j.ID == failed.ID || j.GroupID != failed.GroupID || j.State.Terminal() {
			continue
		}
		actions = append(actions, Action{
			Kind:    ActionCancel,
			JobID:   j.ID,
			Machine: j.Machine,
			Reason:  "fail-fast: sibling " + failed.ID + " failed",
		})
	}
	return actions
}

// SupersedeTargets returns Cancel actions for older active jobs sharing the same supersede key.
func SupersedeTargets(incoming model.Job, active []model.Job) []Action {
	if incoming.SupersedeKey == "" {
		return nil
	}
	var actions []Action
	for _, j := range active {
		if j.ID == incoming.ID || j.SupersedeKey != incoming.SupersedeKey || j.State.Terminal() {
			continue
		}
		actions = append(actions, Action{
			Kind:    ActionCancel,
			JobID:   j.ID,
			Machine: j.Machine,
			Reason:  "superseded by " + incoming.ID,
		})
	}
	return actions
}

// FindInFlightDuplicate returns an active queued/running job with the same
// dedupe key. A canary job never attaches: it exists to run the staged build.
func FindInFlightDuplicate(incoming model.Job, active []model.Job) (model.Job, bool) {
	if incoming.DedupeKey == "" || incoming.Canary != "" || incoming.NoCache {
		return model.Job{}, false
	}
	for _, j := range active {
		if j.ID != incoming.ID && j.DedupeKey == incoming.DedupeKey &&
			(j.State == model.StateQueued || j.State == model.StateRunning) {
			return j, true
		}
	}
	return model.Job{}, false
}
