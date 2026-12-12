package scheduler

import (
	"strconv"
	"strings"
	"time"

	"github.com/hanzhad/docker-ci-gate/internal/config"
	"github.com/hanzhad/docker-ci-gate/internal/forge"
)

// PodState describes a running or booting Kata runner pod tracked by the daemon.
type PodState struct {
	PodID      string    `json:"pod_id"`
	RunnerID   int64     `json:"runner_id"`
	RunnerName string    `json:"runner_name"`
	Repo       string    `json:"repo"`
	SlotClass  string    `json:"slot_class"`
	JobClass   string    `json:"job_class"`
	JobID      int64     `json:"job_id,omitempty"`
	State      string    `json:"state"` // booting, idle, busy, draining, stopping
	StartedAt  time.Time `json:"started_at"`
}

// IssuedEntry records a runner pod issued for a specific queued job.
type IssuedEntry struct {
	PodID      string
	RunnerID   int64
	RunnerName string
	IssuedAt   time.Time
}

// HostMetrics captures live host memory and load average for a scheduling tick.
type HostMetrics struct {
	MemAvailableMiB int     `json:"mem_available_mib"`
	LoadAvg1m       float64 `json:"loadavg_1m"`
}

// BudgetState tracks daily job consumption.
type BudgetState struct {
	DailyLimit int `json:"daily_limit"`
	UsedToday  int `json:"used_today"`
}

// Exhausted reports whether the daily job budget is exhausted (0 = unlimited).
func (b BudgetState) Exhausted() bool {
	return b.DailyLimit > 0 && b.UsedToday >= b.DailyLimit
}

// SpawnAction instructs the daemon to create one runner pod for a queued job.
type SpawnAction struct {
	Job       forge.Job
	SlotClass string
	JobClass  string
	Limits    config.SlotClassConfig
}

// ReapAction instructs the daemon to run atomic DELETE .../runners/{id} before SIGTERM.
type ReapAction struct {
	PodID    string
	RunnerID int64
	Repo     string
}

// QueueCounts summarizes eligible queued jobs per canonical class.
type QueueCounts struct {
	Little          int  `json:"little"`
	Big             int  `json:"big"`
	Mega            int  `json:"mega"`
	DrainingForMega bool `json:"draining_for_mega"`
}

// TickPlan is the deterministic output of one scheduling tick.
type TickPlan struct {
	Spawns          []SpawnAction
	Reaps           []ReapAction
	Queue           QueueCounts
	DrainingForMega bool
}

// Engine maintains scheduler state across ticks.
type Engine struct {
	Cfg        config.Config
	Issued     map[int64]IssuedEntry
	FirstSeen  map[int64]time.Time
	nodeLabels map[string]struct{}
}

// NewEngine creates a scheduler Engine for cfg.
func NewEngine(cfg config.Config) *Engine {
	return &Engine{
		Cfg:        cfg,
		Issued:     make(map[int64]IssuedEntry),
		FirstSeen:  make(map[int64]time.Time),
		nodeLabels: cfg.NodeLabels(),
	}
}

// PodLabels returns the required container labels for a runner pod.
func PodLabels(runnerID int64, slotClass, jobClass string) map[string]string {
	return map[string]string{
		"ci-gate.runner-id":  strconv.FormatInt(runnerID, 10),
		"ci-gate.slot-class": slotClass,
		"ci-gate.job-class":  jobClass,
	}
}

// ClassifyJob validates job labels against node capabilities and resolves
// built-in v1 aliases into a single canonical class (little, big, or mega).
func ClassifyJob(job forge.Job, cfg config.Config, nodeLabels map[string]struct{}) (string, bool) {
	hasSelfHosted := false
	matchedClasses := make(map[string]struct{})

	for _, lbl := range job.Labels {
		if strings.EqualFold(lbl, "self-hosted") {
			hasSelfHosted = true
		}
		if _, ok := nodeLabels[lbl]; !ok {
			return "", false
		}
		if config.IsValidClass(lbl) {
			matchedClasses[lbl] = struct{}{}
			continue
		}
		if canonical, ok := cfg.LabelAliases[lbl]; ok && config.IsValidClass(canonical) {
			matchedClasses[canonical] = struct{}{}
		}
	}

	if !hasSelfHosted || len(matchedClasses) != 1 {
		return "", false
	}
	for class := range matchedClasses {
		if !cfg.ClassEnabled(class) {
			return "", false
		}
		return class, true
	}
	return "", false
}

// RecordIssued tracks a newly spawned pod for jobID.
func (e *Engine) RecordIssued(jobID int64, entry IssuedEntry) {
	e.Issued[jobID] = entry
}

// PlanTick computes spawns and cold_quiet reaps for one scheduling tick.
func (e *Engine) PlanTick(
	now time.Time,
	pods []PodState,
	queuedJobs []forge.Job,
	host HostMetrics,
	budget BudgetState,
	paused bool,
) TickPlan {
	var plan TickPlan

	activePods := make(map[string]PodState, len(pods))
	runnerClaimedJob := make(map[int64]int64)
	usedSlots := map[string]int{
		config.ClassLittle: 0,
		config.ClassBig:    0,
		config.ClassMega:   0,
	}
	ciUsedMiB := 0

	for _, p := range pods {
		activePods[p.PodID] = p
		if p.RunnerID != 0 && p.JobID != 0 {
			runnerClaimedJob[p.RunnerID] = p.JobID
		}
		usedSlots[p.SlotClass]++
		if sc, ok := e.Cfg.ClassConfig(p.JobClass); ok {
			ciUsedMiB += sc.MemoryMiB
		}
		if (p.State == "booting" || p.State == "idle") && now.Sub(p.StartedAt) >= e.Cfg.BootGrace() {
			plan.Reaps = append(plan.Reaps, ReapAction{
				PodID:    p.PodID,
				RunnerID: p.RunnerID,
				Repo:     p.Repo,
			})
		}
	}

	queuedByID := make(map[int64]forge.Job, len(queuedJobs))
	for _, j := range queuedJobs {
		queuedByID[j.ID] = j
		if _, seen := e.FirstSeen[j.ID]; !seen {
			e.FirstSeen[j.ID] = now
		}
		if j.RunnerID != 0 {
			runnerClaimedJob[j.RunnerID] = j.ID
		}
	}
	for id := range e.FirstSeen {
		if _, stillQueued := queuedByID[id]; !stillQueued {
			delete(e.FirstSeen, id)
		}
	}

	// Reset stale issued entries.
	for jobID, entry := range e.Issued {
		if _, stillQueued := queuedByID[jobID]; !stillQueued {
			delete(e.Issued, jobID)
			continue
		}
		if _, podAlive := activePods[entry.PodID]; !podAlive {
			delete(e.Issued, jobID)
			continue
		}
		if claimed, ok := runnerClaimedJob[entry.RunnerID]; ok && claimed != jobID {
			delete(e.Issued, jobID)
			continue
		}
		if now.Sub(entry.IssuedAt) > e.Cfg.ClaimTimeout() {
			delete(e.Issued, jobID)
			continue
		}
	}

	// Classify eligible queued jobs.
	byClass := map[string][]forge.Job{
		config.ClassLittle: nil,
		config.ClassBig:    nil,
		config.ClassMega:   nil,
	}
	for _, j := range queuedJobs {
		class, ok := ClassifyJob(j, e.Cfg, e.nodeLabels)
		if !ok {
			continue
		}
		if _, alreadyIssued := e.Issued[j.ID]; alreadyIssued {
			continue
		}
		byClass[class] = append(byClass[class], j)
	}

	plan.Queue = QueueCounts{
		Little: len(byClass[config.ClassLittle]),
		Big:    len(byClass[config.ClassBig]),
		Mega:   len(byClass[config.ClassMega]),
	}

	// Non-livelocking mega drain barrier.
	megaFitsIfEmpty := host.MemAvailableMiB+ciUsedMiB-e.Cfg.Slots.Mega.MemoryMiB >= e.Cfg.MemoryFloorMiB
	megaFitsNow := host.MemAvailableMiB-e.Cfg.Slots.Mega.MemoryMiB >= e.Cfg.MemoryFloorMiB
	if len(byClass[config.ClassMega]) > 0 &&
		e.Cfg.Slots.Mega.Count >= 1 &&
		len(pods) > 0 &&
		!megaFitsNow &&
		megaFitsIfEmpty {
		plan.DrainingForMega = true
		plan.Queue.DrainingForMega = true
	}

	if paused || budget.Exhausted() || host.LoadAvg1m > e.Cfg.MaxLoadAvg {
		return plan
	}

	availMB := host.MemAvailableMiB
	remainingBudget := -1
	if budget.DailyLimit > 0 {
		remainingBudget = budget.DailyLimit - budget.UsedToday
	}

	trySpawn := func(job forge.Job, slotClass, jobClass string) bool {
		if remainingBudget == 0 {
			return false
		}
		slotCfg, ok := e.Cfg.ClassConfig(slotClass)
		if !ok || usedSlots[slotClass] >= slotCfg.Count {
			return false
		}
		jobCfg, ok := e.Cfg.ClassConfig(jobClass)
		if !ok {
			return false
		}
		if availMB-jobCfg.MemoryMiB < e.Cfg.MemoryFloorMiB {
			return false
		}
		usedSlots[slotClass]++
		availMB -= jobCfg.MemoryMiB
		if remainingBudget > 0 {
			remainingBudget--
		}
		plan.Spawns = append(plan.Spawns, SpawnAction{
			Job:       job,
			SlotClass: slotClass,
			JobClass:  jobClass,
			Limits:    jobCfg,
		})
		return true
	}

	// 1. Mega jobs first.
	for _, j := range byClass[config.ClassMega] {
		trySpawn(j, config.ClassMega, config.ClassMega)
	}

	if plan.DrainingForMega {
		return plan
	}

	// 2. Big jobs into big slots.
	for _, j := range byClass[config.ClassBig] {
		trySpawn(j, config.ClassBig, config.ClassBig)
	}

	// 3. Little jobs into little slots, then big stealing little after steal_after.
	var unplacedLittle []forge.Job
	for _, j := range byClass[config.ClassLittle] {
		if !trySpawn(j, config.ClassLittle, config.ClassLittle) {
			unplacedLittle = append(unplacedLittle, j)
		}
	}

	for _, j := range unplacedLittle {
		if e.Cfg.Slots.Little.Count > 0 {
			waitStart := e.FirstSeen[j.ID]
			if !j.CreatedAt.IsZero() && j.CreatedAt.Before(waitStart) {
				waitStart = j.CreatedAt
			}
			if now.Sub(waitStart) < e.Cfg.StealAfter() {
				continue
			}
		}
		trySpawn(j, config.ClassBig, config.ClassLittle)
	}

	return plan
}
