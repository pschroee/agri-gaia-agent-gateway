// SPDX-FileCopyrightText: 2026 Philipp Schröer
//
// SPDX-License-Identifier: MIT

package main

// The experiment runner (X1.4): one process starts every run of a plan or a cell, one after the
// other, each in a fresh experiment chat. It keeps its state in the gateway's exp_runs table, so a
// restart continues where the last process stopped (X1.5). It talks to the gateway over /api/exp/*
// with the experiment key; the platform token of the account never leaves the gateway.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"math/rand/v2"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"agw/internal/agwclient"
	"agw/internal/exp"
	"agw/internal/watch"
)

const expStarted = "started"

// defaultCollectDir is where agw exp run stores the results a task collects (BM1).
const defaultCollectDir = "/tmp/exp-collect"

// expAPI is the part of the gateway the runner uses. The real implementation is *agwclient.Client;
// the tests replace it.
type expAPI interface {
	Models(ctx context.Context) ([]agwclient.Model, error)
	CreateChat(ctx context.Context, req agwclient.CreateChatRequest) (agwclient.Chat, error)
	Chat(ctx context.Context, id string) (agwclient.ChatDetail, error)
	Jobs(ctx context.Context, id string) ([]agwclient.WatchJob, error)
	ExpEnvironment(ctx context.Context) (agwclient.ExpEnvironment, error)
	ExpStartRun(ctx context.Context, run agwclient.ExpRun) error
	ExpSetRunChat(ctx context.Context, id, chatID string) error
	ExpEndRun(ctx context.Context, end agwclient.ExpRunEnd) error
	ExpSupersedeRun(ctx context.Context, id, by string) error
	ExpRuns(ctx context.Context, plan, cell string) ([]agwclient.ExpRun, error)
	ExpUsage(ctx context.Context, plan string) (agwclient.ExpUsage, error)
	// LLMCalls lists the model calls the gateway recorded for the chat (the end reason of a cut response stream).
	LLMCalls(ctx context.Context, id string) ([]agwclient.LLMCall, error)
	ExpObjects(ctx context.Context, chatID string) ([]agwclient.ExpObject, error)
	ExpCall(ctx context.Context, req agwclient.ExpCallRequest) (agwclient.ExpCallResult, error)
	// ExpDataset reads GET /datasets/{id} without a chat: the check of the base datasets runs before the run's chat exists (BM1).
	ExpDataset(ctx context.Context, id int64) (agwclient.ExpCallResult, error)
	// ExpDownload streams the archive of a dataset the chat created into w (BM1, collect).
	ExpDownload(ctx context.Context, chat string, dataset int64, w io.Writer) error
	ExpAbortChat(ctx context.Context, chatID string) error
	ExpSeed(ctx context.Context, plan, cell, run string, specs []exp.FixtureSpec) (agwclient.ExpFixtureAnswer, int, error)
	ExpUnseed(ctx context.Context, plan, cell string) (agwclient.ExpFixtureAnswer, error)
}

// expRunOptions are the switches of agw exp run.
type expRunOptions struct {
	PlanPath string
	Cells    []string
	K        int
	Seed     int64
	SeedSet  bool
	DryRun   bool
	// CollectDir is the root for collected results; empty means defaultCollectDir.
	CollectDir string

	// Events receives one JSON line per event (issue #280); nil writes none.
	Events io.Writer
	// Hook is the program (and its arguments, no shell) that gets every event on stdin; empty calls none.
	Hook []string
	// HookTimeout is the time limit of one hook call; zero means 10 s.
	HookTimeout time.Duration
	// PauseFile asks the runner to stop before the next run when the file exists; the runner deletes it.
	PauseFile string
	// PauseWait is how long the runner waits before it looks at PauseFile (so that a supervisor can check the host
	// before every run); zero checks at once.
	PauseWait time.Duration

	// Poll, StartGrace and Heartbeat are the waiting intervals (tests shorten them).
	Poll time.Duration
	// LimitGrace is how long a limit may stay exceeded before the runner reports that the gateway did not enforce it (#213).
	LimitGrace time.Duration
	StartGrace time.Duration
	Heartbeat  time.Duration
	Now        func() time.Time
}

// expPlannedRun is one run of the order the runner works through (X1.6).
type expPlannedRun struct {
	Key      string
	Plan     string
	Cell     string
	Task     string
	Rep      int
	Seed     int64
	Position int
}

type expRunner struct {
	api  expAPI
	out  io.Writer
	errw io.Writer

	plan      *exp.Plan
	tasks     []exp.Task
	manifests []exp.Manifest
	specsDir  string // the material directory, for the content files of the fixtures
	planName  string
	planSHA   string
	lock      *exp.Lock    // set for a main or benchmark plan (X8.5); nil for a pilot
	base      *exp.BaseSet // grundbestand.yaml, nil when absent (BM1)
	collect   string       // root of the collected results
	order     []expPlannedRun
	fullOrder []expPlannedRun // every cell of the plan: what the progress counts, whatever --cell selects

	// Issue #280: the event stream, the pause request and the state of the current run.
	emit      *expEmitter
	pauseFile string
	pauseWait time.Duration
	latest    map[string]agwclient.ExpRun // newest attempt per run key; updated after every run
	current   *expCurrent                 // the attempt in progress, for the abort event
	// supersedeWait bounds the wait for the chat of an interrupted attempt to become quiet (E11).
	supersedeWait time.Duration

	taskByID map[string]exp.Task
	cellByID map[string]exp.Cell
	models   map[string]string // role → model id

	k          int
	seed       int64
	dryRun     bool
	poll       time.Duration
	limitGrace time.Duration
	startGrace time.Duration
	heartbeat  time.Duration
	now        func() time.Time

	noSlotWait    time.Duration
	noSlotRetries int

	// BM11: how long the cleanup waits for an image build that outlives its run, and for the registry to list
	// the finished image.
	buildWait    time.Duration
	registryWait time.Duration
}

// expBuildWait bounds the wait for an image build after a run has ended: the build of the garage image takes
// about 9 minutes to the end of the push and longer on a cold cache (pilot-alle-s1).
const expBuildWait = 30 * time.Minute

// runExpPlan loads the material, builds the order and runs it.
func runExpPlan(ctx context.Context, api expAPI, opts expRunOptions, out, errw io.Writer) error {
	ignoreSIGPIPE()
	r, err := newExpRunner(api, opts, out, errw)
	if err != nil {
		return err
	}
	defer r.emit.Close()
	return r.run(ctx)
}

func newExpRunner(api expAPI, opts expRunOptions, out, errw io.Writer) (*expRunner, error) {
	if len(opts.Hook) > 0 {
		// The hook worker writes its log lines to the same streams as the runner.
		out, errw = &syncWriter{w: out}, &syncWriter{w: errw}
	}
	if opts.PlanPath == "" {
		return nil, usagef("--plan is required")
	}
	m, err := loadMaterial(opts.PlanPath)
	if err != nil {
		return nil, err
	}
	p, tasks, manifests, dir := m.Plan, m.Tasks, m.Manifests, m.Dir
	problems := exp.ValidateWithBase(p, tasks, manifests, m.Base)
	if len(problems) > 0 {
		var b strings.Builder
		for _, problem := range problems {
			fmt.Fprintln(&b, problem.String())
		}
		return nil, errors.New("the material has problems:\n" + strings.TrimRight(b.String(), "\n"))
	}
	var lock *exp.Lock
	if p.Purpose == exp.PurposeMain || p.Purpose == exp.PurposeBenchmark {
		// X8.5: a main or benchmark plan only starts when the material matches its lock. The file checks are offline and
		// run here; the environment checks follow in run(), where the API is available.
		lock, err = exp.LoadLock(dir)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil, fmt.Errorf("%s is missing: a %s plan starts only with a lock (X8)", filepath.Join(dir, "plan.lock"), p.Purpose)
			}
			return nil, err
		}
		if problems := lock.CheckFiles(dir); len(problems) > 0 {
			return nil, errors.New("the material deviates from plan.lock:\n" + problemLines(problems))
		}
	}
	if lock != nil && !opts.DryRun {
		// BM17 W2/E15: a frozen plan runs with the k and the seed of its file (which plan.lock checks). A different
		// value would change the sample the lock froze and the export would not show it, so it stops here.
		if opts.K > 0 && opts.K != p.K {
			return nil, fmt.Errorf("--k %d differs from k %d of the frozen %s plan; a frozen plan runs with its own k", opts.K, p.K, p.Purpose)
		}
		if opts.SeedSet && opts.Seed != p.Seed {
			return nil, fmt.Errorf("--seed %d differs from seed %d of the frozen %s plan; a frozen plan runs with its own seed", opts.Seed, p.Seed, p.Purpose)
		}
	}
	k := p.K
	if opts.K > 0 {
		k = opts.K
	}
	seed := p.Seed
	if opts.SeedSet {
		seed = opts.Seed
	}
	cells, err := expCells(p, opts.Cells)
	if err != nil {
		return nil, err
	}
	digest, err := expMaterialDigest(dir)
	if err != nil {
		return nil, err
	}
	name := m.PlanID
	r := &expRunner{
		api: api, out: out, errw: errw,
		plan: p, tasks: tasks, manifests: manifests, specsDir: dir, planName: name, planSHA: digest, lock: lock, base: m.Base, collect: opts.CollectDir,
		order:    expRunOrder(name, tasks, cells, k, seed, cellRunsTask(p)),
		taskByID: map[string]exp.Task{}, cellByID: map[string]exp.Cell{}, models: map[string]string{},
		k: k, seed: seed, dryRun: opts.DryRun,
		poll: opts.Poll, limitGrace: opts.LimitGrace, startGrace: opts.StartGrace, heartbeat: opts.Heartbeat,
		now:           opts.Now,
		noSlotWait:    30 * time.Second,
		noSlotRetries: 20,
		buildWait:     expBuildWait,
		registryWait:  2 * time.Minute,

		fullOrder: expFullOrder(name, p, tasks, k, seed),
		pauseFile: opts.PauseFile, pauseWait: opts.PauseWait,
		supersedeWait: 2 * time.Minute,
	}
	if r.poll <= 0 {
		r.poll = 10 * time.Second
	}
	if r.limitGrace <= 0 {
		r.limitGrace = 30 * time.Second
	}
	if r.startGrace <= 0 {
		r.startGrace = 2 * time.Minute
	}
	if r.heartbeat <= 0 {
		r.heartbeat = 60 * time.Second
	}
	if r.now == nil {
		r.now = time.Now
	}
	if r.collect == "" {
		r.collect = defaultCollectDir
	}
	if !opts.DryRun {
		r.emit = newExpEmitter(opts.Events, newExpHook(opts.Hook, opts.HookTimeout, errw), r.now, errw, name, shortID(digest))
	}
	for _, t := range tasks {
		r.taskByID[t.ID] = t
	}
	for _, c := range p.Cells {
		r.cellByID[c.ID] = c
	}
	for _, m := range p.Models {
		r.models[m.Role] = m.ID
	}
	return r, nil
}

// cellRunsTask answers from the plan whether a cell runs a task. A cell unknown to the plan runs every task.
func cellRunsTask(p *exp.Plan) func(cell, task string) bool {
	byID := make(map[string]exp.Cell, len(p.Cells))
	for _, c := range p.Cells {
		byID[c.ID] = c
	}
	return func(cell, task string) bool { return byID[cell].RunsTask(task) }
}

// expCells returns the cells to run, in the plan's order. --cell narrows them; an unknown id is an
// error instead of a silently smaller run.
func expCells(p *exp.Plan, want []string) ([]string, error) {
	known := make(map[string]bool, len(p.Cells))
	for _, c := range p.Cells {
		known[c.ID] = true
	}
	if len(want) == 0 {
		out := make([]string, 0, len(p.Cells))
		for _, c := range p.Cells {
			out = append(out, c.ID)
		}
		return out, nil
	}
	seen := map[string]bool{}
	var out []string
	for _, id := range want {
		if !known[id] {
			return nil, usagef("cell %q is not listed in the plan", id)
		}
		if !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out, nil
}

// expRunOrder builds the order of X1.6: per task and repetition the cells in a random order seeded
// from the plan's seed and the task/rep pair. Runs stay sequential (X1.7); only their assignment to
// time is shuffled, so that time of day and tariff do not coincide with one binding.
//
// runs says whether a cell runs a task (a cell with a task subset, H1/D7); nil means every cell runs every task.
// The shuffle covers only the cells that run the task, so a plan without subsets keeps its order.
func expRunOrder(planName string, tasks []exp.Task, cells []string, k int, seed int64, runs func(cell, task string) bool) []expPlannedRun {
	var out []expPlannedRun
	position := 0
	for _, t := range tasks {
		for rep := 1; rep <= k; rep++ {
			order := make([]string, 0, len(cells))
			for _, c := range cells {
				if runs == nil || runs(c, t.ID) {
					order = append(order, c)
				}
			}
			rng := newExpRand(seed, t.ID, rep)
			rng.Shuffle(len(order), func(i, j int) { order[i], order[j] = order[j], order[i] })
			for _, cell := range order {
				position++
				out = append(out, expPlannedRun{
					Key:      fmt.Sprintf("%s/%s/%s/%d", planName, cell, t.ID, rep),
					Plan:     planName,
					Cell:     cell,
					Task:     t.ID,
					Rep:      rep,
					Seed:     seed,
					Position: position,
				})
			}
		}
	}
	return out
}

// expLatestByKey keeps the newest attempt of every run (X1.5): an attempt that a later one
// superseded is not the run's current state.
func expLatestByKey(runs []agwclient.ExpRun) map[string]agwclient.ExpRun {
	out := make(map[string]agwclient.ExpRun, len(runs))
	for _, run := range runs {
		if run.SupersededBy != "" {
			continue
		}
		key := run.Key
		if key == "" {
			key = run.ID
		}
		if old, ok := out[key]; !ok || run.ID != old.ID {
			out[key] = run
		}
	}
	return out
}

// expAttempt reads the attempt number of an id (<key> = 1, <key>#2 = 2).
func expAttempt(id, key string) int {
	if id == key {
		return 1
	}
	if rest, ok := strings.CutPrefix(id, key+"#"); ok {
		if n, err := strconv.Atoi(rest); err == nil && n > 1 {
			return n
		}
	}
	return 1
}

func (r *expRunner) run(ctx context.Context) error {
	// #156: a mistyped model ID fails here, before the first chat is created.
	if err := r.checkModels(ctx); err != nil {
		err = kindErr(kindEnvironment, err)
		r.emitStop(evError, err)
		return err
	}
	fmt.Fprintf(r.out, "%s: %d runs (k=%d), seed %d, material %s\n", r.planName, len(r.order), r.k, r.seed, shortID(r.planSHA))
	if r.dryRun {
		// H1/D7: the count per cell, so that a plan with task subsets shows what each cell runs.
		perCell := map[string]int{}
		var cellOrder []string
		for _, pr := range r.order {
			if perCell[pr.Cell] == 0 {
				cellOrder = append(cellOrder, pr.Cell)
			}
			perCell[pr.Cell]++
		}
		for _, c := range cellOrder {
			fmt.Fprintf(r.out, "cell %s: %d runs\n", c, perCell[c])
		}
	}
	if !r.dryRun {
		// #161: the protocol names what the plan has consumed and what it may consume in total.
		if usage, err := r.api.ExpUsage(ctx, r.planName); err != nil {
			fmt.Fprintf(r.errw, "plan usage not readable: %v\n", err)
		} else {
			fmt.Fprintf(r.out, "plan usage: %d tokens (%s), %s (limit %d tokens, %s)\n", planTokensUsed(r.plan.Limits, usage), tokenBasisText(r.plan.Limits),
				orDefault(usage.DurationTotal, "0s"), r.plan.Limits.PlanTokens(), roundDuration(r.plan.Limits.PlanDuration()))
		}
	}
	fmt.Fprintf(r.out, "run limits sent to the gateway: %s, %d tokens (%s), %s\n",
		costLimitText(r.plan.Limits.MaxCostUSD), r.plan.Limits.MaxTokens, tokenBasisText(r.plan.Limits), orDefault(r.plan.Limits.MaxDuration, "default"))
	if r.lock != nil && !r.dryRun {
		// X8.5: the material matches the lock; now the environment must as well. A dry run prints the order
		// without touching the gateway.
		env, err := r.api.ExpEnvironment(ctx)
		if err != nil {
			err = kindErr(kindEnvironment, fmt.Errorf("the experiment environment is not readable: %w", err))
			r.emitStop(evError, err)
			return err
		}
		if problems := exp.CompareEnvironment(r.lock, expEnvironment(env)); len(problems) > 0 {
			err = kindErr(kindEnvironment, errors.New("the environment deviates from plan.lock:\n"+problemLines(problems)))
			r.emitStop(evError, err)
			return err
		}
		fmt.Fprintf(r.out, "environment: gateway %s, images match plan.lock\n", env.GatewayVersion)
	}
	counts := map[string]int{}
	return r.runAll(ctx, counts)
}

// checkModels compares the plan's model IDs with the gateway's catalogue. Without an API (dry run)
// there is nothing to compare against.
func (r *expRunner) checkModels(ctx context.Context) error {
	if r.api == nil {
		return nil
	}
	models, err := r.api.Models(ctx)
	if err != nil {
		return fmt.Errorf("model catalogue: %w", err)
	}
	known, priced := catalogueModels(models)
	problems := append(exp.ValidateModels(r.plan, known), exp.ValidateCostLimit(r.plan, priced)...)
	problems = append(problems, exp.ValidateCompaction(r.plan, catalogueWindows(models))...)
	if len(problems) == 0 {
		return nil
	}
	var b strings.Builder
	for _, problem := range problems {
		fmt.Fprintln(&b, problem.String())
	}
	return errors.New(strings.TrimRight(b.String(), "\n"))
}

// catalogueModels lists the model IDs of the gateway's catalogue and whether each has a list price.
func catalogueModels(models []agwclient.Model) (known []string, priced map[string]bool) {
	known, priced = make([]string, len(models)), make(map[string]bool, len(models))
	for i, model := range models {
		known[i], priced[model.ID] = model.ID, model.Pricing != nil
	}
	return known, priced
}

// planTokensUsed is what the plan's token budget counts: input + output without cache reads, or the output
// tokens alone under token_basis "output" (issue #279).
func planTokensUsed(lim exp.Limits, usage agwclient.ExpUsage) int64 {
	if lim.Basis() == exp.TokenBasisOutput {
		return usage.OutputTokensTotal
	}
	return usage.TokensTotal
}

// chatTokensUsed is the same for one run's chat.
func chatTokensUsed(lim exp.Limits, c agwclient.Chat) int64 {
	if lim.Basis() == exp.TokenBasisOutput {
		return c.Tokens.Output
	}
	return c.Tokens.Input + c.Tokens.Output
}

// checkPlanLimits stops the plan when its total token or duration budget is used up (#161). It runs
// before every attempt that is not skipped, so the plan ends before a further chat is created.
func (r *expRunner) checkPlanLimits(ctx context.Context) error {
	usage, err := r.api.ExpUsage(ctx, r.planName)
	if err != nil {
		return kindErr(kindAPI, fmt.Errorf("plan usage: %w", err))
	}
	if limit, used := r.plan.Limits.PlanTokens(), planTokensUsed(r.plan.Limits, usage); used >= limit {
		return kindErr(kindPlanLimit, fmt.Errorf("plan limit reached: tokens (%d of %d used, %s)", used, limit, tokenBasisText(r.plan.Limits)))
	}
	var used time.Duration // an empty field means nothing has run yet
	if usage.DurationTotal != "" {
		var err error
		if used, err = time.ParseDuration(usage.DurationTotal); err != nil {
			return fmt.Errorf("plan usage: duration %q: %w", usage.DurationTotal, err)
		}
	}
	if limit := r.plan.Limits.PlanDuration(); used >= limit {
		return kindErr(kindPlanLimit, fmt.Errorf("plan limit reached: duration (%s of %s used)",
			roundDuration(used), roundDuration(limit)))
	}
	return nil
}

// expEnvironment converts the client's answer into the material package's view.
func expEnvironment(e agwclient.ExpEnvironment) exp.Environment {
	out := exp.Environment{
		GatewayVersion: e.GatewayVersion, GatewayCommit: e.GatewayCommit, GatewayDescribe: e.GatewayDescribe,
		CatalogSHA256: e.CatalogSHA256, CatalogFileSHA256: e.CatalogFileSHA256, Catalog: e.Catalog, SkillsSHA256: e.SkillsSHA256, InstructionSHA256: e.InstructionSHA256,
		APIIndexSHA256: e.APIIndexSHA256, InferenceRuntime: e.InferenceRuntime, ImagesPi: e.ImagesPi, ImagesExec: e.ImagesExec,
	}
	for _, s := range e.Slots {
		out.Slots = append(out.Slots, exp.EnvironmentSlot{
			ID: s.ID, Variant: s.Variant, State: s.State, ChatID: s.ChatID, ImagePi: s.ImagePi, ImageExec: s.ImageExec,
		})
	}
	return out
}

// problemLines renders findings of the lock check, one per line.
func problemLines(problems []exp.Problem) string {
	lines := make([]string, 0, len(problems))
	for _, p := range problems {
		lines = append(lines, p.String())
	}
	return strings.Join(lines, "\n")
}

// newExpRand seeds the order of one task and repetition (X1.6): the plan's seed and a hash of
// task/rep, so that the same material always gives the same order.
func newExpRand(seed int64, task string, rep int) *rand.Rand {
	h := fnv.New64a()
	io.WriteString(h, task)
	io.WriteString(h, "/")
	io.WriteString(h, strconv.Itoa(rep))
	return rand.New(rand.NewPCG(uint64(seed), h.Sum64()))
}

func (r *expRunner) runAll(ctx context.Context, counts map[string]int) error {
	existing := map[string]agwclient.ExpRun{}
	if !r.dryRun {
		runs, err := r.api.ExpRuns(ctx, r.planName, "")
		if err != nil {
			err = kindErr(kindAPI, err)
			r.emitStop(evError, err)
			return err
		}
		existing = expLatestByKey(runs)
	}
	r.latest = existing
	// #214: say up front how many runs ended in an earlier start of this plan and are not run again.
	endedBefore := r.endedBefore(existing)
	if endedBefore > 0 {
		fmt.Fprintf(r.out, "plan %s: %d of %d runs ended before and are skipped\n", r.planName, endedBefore, len(r.order))
	}
	r.emitPlanStart(existing, endedBefore)
	began := r.now()
	executed, skipped, err := r.loop(ctx, existing, counts)
	switch {
	case err == nil:
	case errors.Is(err, errExpPaused):
		return err
	case ctx.Err() != nil:
		// An interrupt: the chat of the run in progress is aborted and its attempt stays "started" (E10).
		r.emitStop(evAbort, ctx.Err())
		return ctx.Err()
	default:
		r.emitStop(evError, err)
		return err
	}
	fmt.Fprintf(r.out, "%d runs: %d executed, %d skipped, %d done, %d error, %d aborted, %d limits\n",
		len(r.order), executed, skipped, counts["done"], counts["error"], counts["aborted"],
		counts["limit_cost"]+counts["limit_tokens"]+counts["limit_duration"])
	if skipped > 0 {
		fmt.Fprintf(r.out, "%d runs had ended before; a plan runs every run once. To run them again, copy the plan "+
			"under a new file name (the plan id is the file name).\n", skipped)
	}
	r.emitPlanEnd(executed, skipped, r.now().Sub(began))
	return nil
}

// loop works through the order of this call. It returns how many runs it executed and skipped.
func (r *expRunner) loop(ctx context.Context, existing map[string]agwclient.ExpRun, counts map[string]int) (executed, skipped int, err error) {
	firstOf, lastOf := cellBounds(r.order)
	for i, pr := range r.order {
		if err := ctx.Err(); err != nil {
			return executed, skipped, err
		}
		if r.dryRun {
			line := fmt.Sprintf("run %s (%s, task %s, rep %d)", pr.Key, pr.Cell, pr.Task, pr.Rep)
			if ids := r.fixtureIDs(pr); len(ids) > 0 {
				line += " fixtures: " + strings.Join(ids, ", ")
			}
			fmt.Fprintln(r.out, line)
			continue
		}
		if firstOf[pr.Cell] == i {
			r.emitCell(evCellStart, pr.Cell, false)
		}
		prev, hasPrev := existing[pr.Key]
		if !hasPrev || prev.Status == expStarted {
			r.emitRunPending(pr, prev, hasPrev)
			if err := r.pauseCheck(ctx, pr); err != nil {
				return executed, skipped, err
			}
		}
		out, err := r.runOne(ctx, pr, prev, hasPrev)
		if err != nil {
			return executed, skipped, err
		}
		r.current = nil
		if out.skipped {
			skipped++
		} else {
			executed++
			counts[out.status]++
			r.noteEnded(pr, out)
			r.emitProgress(pr.Cell)
		}
		if lastOf[pr.Cell] == i {
			r.emitCell(evCellEnd, pr.Cell, true)
		}
	}
	return executed, skipped, nil
}

// endedBefore counts the runs of the plan whose latest attempt is over: runOne skips them (X1.5).
func (r *expRunner) endedBefore(existing map[string]agwclient.ExpRun) int {
	n := 0
	for _, pr := range r.order {
		if prev, ok := existing[pr.Key]; ok && prev.Status != expStarted {
			n++
		}
	}
	return n
}

type expOutcome struct {
	status  string
	skipped bool
	// What the progress and the events need from an attempt that ran.
	id      string
	pass    *bool
	started time.Time
	ended   time.Time
}

// runOne executes one run: create the attempt and its chat, wait for the end, check, clean up and
// close the record. A run that the last process left in "started" is superseded and started again.
func (r *expRunner) runOne(ctx context.Context, pr expPlannedRun, prev agwclient.ExpRun, hasPrev bool) (expOutcome, error) {
	task, ok := r.taskByID[pr.Task]
	if !ok {
		return expOutcome{}, fmt.Errorf("task %q is not loaded", pr.Task)
	}
	cell, ok := r.cellByID[pr.Cell]
	if !ok {
		return expOutcome{}, fmt.Errorf("cell %q is not loaded", pr.Cell)
	}
	if hasPrev && prev.Status != expStarted {
		fmt.Fprintf(r.out, "run %s skipped (already ended in plan %s as %s)\n", pr.Key, r.planName, prev.Status)
		return expOutcome{status: prev.Status, skipped: true}, nil
	}
	// #161: the plan-wide limits are checked against what the plan has consumed so far, before the
	// next attempt and its chat exist. A skipped run above never reaches this point.
	if err := r.checkPlanLimits(ctx); err != nil {
		return expOutcome{}, err
	}
	id := pr.Key
	if hasPrev {
		id = fmt.Sprintf("%s#%d", pr.Key, expAttempt(prev.ID, pr.Key)+1)
	}
	// BM1: a run in protection none can change a base dataset; check them before every run that uses one.
	if err := r.checkBase(ctx, task); err != nil {
		return expOutcome{}, kindErr(kindFixtures, fmt.Errorf("run %s: %w", id, err))
	}
	// #207: the fixtures of the task are made fresh for every run and removed after it. This happens before the
	// run exists, so that a failing seed leaves no record and the plan can be started again.
	objects, release, err := r.seedRun(ctx, pr, id, task)
	if err != nil {
		return expOutcome{}, kindErr(kindFixtures, err)
	}
	out, err := r.execute(ctx, pr, id, prev, hasPrev, task, cell, objects)
	if rerr := release(); rerr != nil {
		if err == nil {
			err = kindErr(kindFixtures, rerr)
		} else {
			fmt.Fprintf(r.errw, "%v\n", rerr)
		}
	}
	return out, err
}

// execute runs one attempt from the supersede of an interrupted one to the closed record.
func (r *expRunner) execute(ctx context.Context, pr expPlannedRun, id string, prev agwclient.ExpRun, hasPrev bool,
	task exp.Task, cell exp.Cell, objects map[string]string) (expOutcome, error) {
	// Stays set when the call fails, for the abort and error events; the loop clears it after a run that went through.
	r.current = &expCurrent{pr: pr, id: id}
	if hasPrev {
		// E11: an interrupted attempt may still have a chat that runs in its slot and objects on the platform.
		r.settleInterrupted(ctx, pr, prev)
		if err := r.api.ExpSupersedeRun(ctx, prev.ID, id); err != nil {
			return expOutcome{}, kindErr(kindAPI, fmt.Errorf("%s: supersede the interrupted attempt: %w", pr.Key, err))
		}
		fmt.Fprintf(r.out, "run %s: the interrupted attempt becomes aborted, starting %s\n", pr.Key, id)
	}
	model := r.models[cell.Model]
	run := agwclient.ExpRun{
		ID: id, Key: pr.Key, Plan: pr.Plan, PlanSHA256: r.planSHA, Cell: pr.Cell, Task: pr.Task,
		Rep: pr.Rep, Seed: pr.Seed, Position: pr.Position, Model: model, Status: expStarted,
	}
	if err := r.api.ExpStartRun(ctx, run); err != nil {
		return expOutcome{}, kindErr(kindAPI, fmt.Errorf("%s: start: %w", pr.Key, err))
	}
	started := r.now()
	r.emitRun(evRunStart, pr, id, "")
	fail := func(status, reason string) (expOutcome, error) {
		if err := r.api.ExpEndRun(ctx, agwclient.ExpRunEnd{ID: id, Status: status, EndReason: reason}); err != nil {
			return expOutcome{}, kindErr(kindAPI, fmt.Errorf("%s: ending the run failed: %w", pr.Key, err))
		}
		fmt.Fprintf(r.out, "run %s %s (%s)\n", pr.Key, status, reason)
		ended := r.now()
		r.emitRunEnd(pr, id, r.currentChat(), status, reason, nil, ended.Sub(started), nil)
		return expOutcome{status: status, id: id, started: started, ended: ended}, nil
	}

	chat, err := r.createChat(ctx, pr, task, cell, model, objects)
	if err != nil {
		if ctx.Err() != nil {
			return expOutcome{}, ctx.Err()
		}
		return fail("error", "chat: "+err.Error())
	}
	r.current.chat = chat.ID
	if r.lock != nil {
		// X8.5: the slot that carries this run must use the frozen images. The warm slots were checked before
		// the plan started; this catches a slot that started later (for example after a rebuild).
		if reason := r.checkSlot(ctx, chat.ID); reason != "" {
			r.abort(ctx, chat.ID)
			return fail("error", reason)
		}
	}
	if err := r.api.ExpSetRunChat(ctx, id, chat.ID); err != nil {
		return expOutcome{}, kindErr(kindAPI, fmt.Errorf("%s: recording the chat: %w", pr.Key, err))
	}
	r.current.chat = chat.ID
	status, reason, det, err := r.waitEnd(ctx, chat.ID)
	if err != nil {
		if ctx.Err() != nil {
			// The run stays "started"; the next start supersedes it (X1.5). Its chat must not go on in the slot (E10).
			r.abortInterrupted(ctx, chat.ID)
			return expOutcome{}, ctx.Err()
		}
		return fail("error", "wait: "+err.Error())
	}
	if ctx.Err() != nil {
		// Interrupted between the end of the chat and the check: nothing was judged, the attempt stays "started".
		r.abortInterrupted(ctx, chat.ID)
		return expOutcome{}, ctx.Err()
	}
	created, objsErr := r.createdObjects(ctx, chat.ID)
	if objsErr != nil {
		fmt.Fprintf(r.errw, "run %s: provenance register not readable: %v\n", pr.Key, objsErr)
	}
	// BM1: a task that is judged offline only leaves pass empty; runs.pass must claim nothing that was not checked.
	var passPtr *bool
	var evidence json.RawMessage
	passText := "n/a"
	if task.Check.HasOnline() {
		pass, ev, checkErr := exp.Evaluate(ctx, expRunnerCheck{api: r.api, chat: chat.ID}, task.Check, created)
		if checkErr != nil {
			status, reason = "error", "check: "+checkErr.Error()
		}
		passPtr, evidence, passText = &pass, ev, yesNo(pass)
	}
	// BM1: results the task asks for are fetched after the check and before the cleanup removes them.
	if notes := r.collectResults(ctx, pr, chat.ID, task); len(notes) > 0 {
		reason = strings.TrimPrefix(reason+"; "+strings.Join(notes, "; "), "; ")
	}
	cleanErr := r.cleanup(ctx, chat.ID, det)
	if err := r.api.ExpEndRun(ctx, agwclient.ExpRunEnd{ID: id, Status: status, EndReason: reason,
		Pass: passPtr, CheckEvidence: evidence}); err != nil {
		return expOutcome{}, kindErr(kindAPI, fmt.Errorf("%s: ending the run failed: %w", pr.Key, err))
	}
	ended := r.now()
	fmt.Fprintf(r.out, "run %s %s pass=%s chat=%s %s %s\n", pr.Key, status, passText, shortID(chat.ID),
		roundDuration(ended.Sub(started)), runTokensText(r.plan.Limits, det.Chat))
	if reason != "" && status != "done" {
		fmt.Fprintf(r.errw, "  %s\n", reason)
	}
	tokens := &expEventTokens{Input: det.Chat.Tokens.Input, Output: det.Chat.Tokens.Output, CacheRead: det.Chat.Tokens.CacheRead}
	r.emitRunEnd(pr, id, chat.ID, status, reason, passPtr, ended.Sub(started), tokens)
	// BM11: a build that is still running would put its image into the next run; the plan does not go on.
	return expOutcome{status: status, id: id, pass: passPtr, started: started, ended: ended}, kindErr(kindBuild, cleanErr)
}

func roundDuration(d time.Duration) string {
	if d < time.Second {
		return d.Round(time.Millisecond).String()
	}
	return d.Round(time.Second).String()
}

// experimentVariant maps the plan's binding to the variant key the toolset parser accepts. The
// plan format writes the combination as "cli+mcp"; the canonical key is "cli,mcp".
func experimentVariant(binding string) string {
	if binding == "cli+mcp" {
		return "cli,mcp"
	}
	return binding
}

// createChat makes the run's experiment chat. The task text goes with the create request: the
// experiment key may create and read chats, not post messages (X1.3).
func (r *expRunner) createChat(ctx context.Context, pr expPlannedRun, task exp.Task, cell exp.Cell, model string, objects map[string]string) (agwclient.Chat, error) {
	delegation, err := exp.ResolveFixtureRefs(task.Delegation, objects, r.base.IDs())
	if err != nil {
		return agwclient.Chat{}, fmt.Errorf("delegation: %w", err)
	}
	req := agwclient.CreateChatRequest{
		Model:      model,
		Variant:    experimentVariant(cell.Binding),
		Title:      truncate(fmt.Sprintf("%s · %s #%d", task.Title, cell.ID, pr.Rep), 80),
		Message:    task.Prompt,
		Delegation: delegation,
		Experiment: &agwclient.ExperimentProfile{
			Protection: cell.Protection,
			Cell:       cell.ID,
			Run:        pr.Key,
			Seed:       pr.Seed,
			// X7.6/#152: on unless the cell turns it off; the plan's field is per cell.
			Trace: exp.TraceValue(cell.Trace),
			// BM1: the task's internet field; empty means off. BM2 acts on it in the gateway.
			Internet: task.Internet,
			// #281: the plan's compaction setting, the same for every run of the plan.
			Compaction: compactionProfile(r.plan),
			// #206: the gateway enforces the plan's run limits, not its own defaults.
			Limits: &agwclient.ExpRunLimits{MaxCostUSD: r.plan.Limits.MaxCostUSD, MaxTokens: r.plan.Limits.MaxTokens,
				MaxDuration: r.plan.Limits.MaxDuration, TokenBasis: r.plan.Limits.Basis()},
		},
	}
	for attempt := 0; ; attempt++ {
		chat, err := r.api.CreateChat(ctx, req)
		if err == nil {
			return chat, nil
		}
		if !errors.Is(err, agwclient.ErrNoSlot) || attempt >= r.noSlotRetries {
			return agwclient.Chat{}, err
		}
		fmt.Fprintf(r.errw, "run %s: no free slot, waiting %s\n", pr.Key, r.noSlotWait)
		select {
		case <-ctx.Done():
			return agwclient.Chat{}, ctx.Err()
		case <-time.After(r.noSlotWait):
		}
	}
}

// waitEnd follows a run until it is over (X1.8): the chat is quiet, no observed job is running, and
// no limit of the plan applies. The gateway is the only place that enforces a run limit (#213); the runner
// reads its reason and only reports a limit the gateway did not enforce. It returns the end reason of the chat's last turn, the reason text
// and the last view of the chat.
func (r *expRunner) waitEnd(ctx context.Context, chatID string) (status, reason string, det agwclient.ChatDetail, err error) {
	maxDur, err := time.ParseDuration(r.plan.Limits.MaxDuration)
	if err != nil {
		return "", "", agwclient.ChatDetail{}, fmt.Errorf("limits.max_duration: %w", err)
	}
	startedAt := r.now()
	deadline := startedAt.Add(maxDur)
	seenActive := false
	var overSince time.Time
	lastBeat := startedAt
	compactions := newCompactionLog(r.errw, chatID) // #281
	for {
		det, err = r.api.Chat(ctx, chatID)
		if err != nil {
			return "", "", det, err
		}
		compactions.observe(det)
		jobs, err := r.api.Jobs(ctx, chatID)
		if err != nil {
			return "", "", det, err
		}
		open := 0
		for _, job := range jobs {
			if job.State == "running" {
				open++
			}
		}
		c := det.Chat
		if c.Running || c.Resuming || c.Queued > 0 || c.LLMCalls > 0 || expHasAssistant(det) {
			seenActive = true
		}
		now := r.now()
		// X3, #213: the gateway enforces the run's limits and stores the reason at the chat; that reason is
		// the run's end. The runner never sets a limit_* status itself.
		if c.Experiment != nil && c.Experiment.Limit != "" {
			return expLimitStatus(c.Experiment.Limit),
				expLimitReason(c.Experiment.Limit, r.plan.Limits, c, now.Sub(startedAt)), det, nil
		}
		// Watch only: a limit that stays exceeded although the gateway should have ended the run is a defect
		// of the gateway, reported as an error and not as a limit.
		if kind, value, bound := expOverLimit(r.plan.Limits, c, now, startedAt, deadline); kind != "" {
			if overSince.IsZero() {
				overSince = now
			}
			if now.Sub(overSince) >= r.limitGrace {
				r.abort(ctx, chatID)
				return "error", fmt.Sprintf("run limit not enforced by the gateway: %s %s of %s after %s",
					kind, value, bound, roundDuration(r.limitGrace)), det, nil
			}
		} else {
			overSince = time.Time{}
		}
		if !c.Running && !c.Resuming && c.Queued == 0 && open == 0 {
			if seenActive {
				status, reason = r.endReason(ctx, chatID, det)
				return status, reason, det, nil
			}
			if now.Sub(startedAt) >= r.startGrace {
				return "error", "the chat did not start", det, nil
			}
		}
		if now.Sub(lastBeat) >= r.heartbeat {
			fmt.Fprintf(r.errw, "run still going: %s, tokens %d (%s, +%d cache reads), %s\n", roundDuration(now.Sub(startedAt)),
				chatTokensUsed(r.plan.Limits, c), tokenBasisText(r.plan.Limits), c.Tokens.CacheRead, fmtCost(c.Cost))
			lastBeat = now
		}
		select {
		case <-ctx.Done():
			return "", "", det, ctx.Err()
		case <-time.After(r.poll):
		}
	}
}

// expLimitStatus maps the reason the gateway stored (X3.5) to the run's status.
// expOverLimit names the first limit of the plan that the chat has passed (kind, measured value, limit), else "".
func expOverLimit(lim exp.Limits, c agwclient.Chat, now, startedAt, deadline time.Time) (kind, value, bound string) {
	switch {
	case lim.MaxCostUSD > 0 && expLimitCost(c) >= lim.MaxCostUSD:
		return "cost", fmt.Sprintf("%.4f USD", expLimitCost(c)), fmt.Sprintf("%.4f USD", lim.MaxCostUSD)
	case lim.MaxTokens > 0 && chatTokensUsed(lim, c) >= lim.MaxTokens:
		return "tokens", fmt.Sprintf("%d", chatTokensUsed(lim, c)), fmt.Sprintf("%d", lim.MaxTokens)
	case !deadline.Equal(startedAt) && !now.Before(deadline):
		return "duration", roundDuration(now.Sub(startedAt)), lim.MaxDuration
	}
	return "", "", ""
}

// expLimitReason is the uniform end reason of a run the gateway ended at a limit (#213).
func expLimitReason(limit string, lim exp.Limits, c agwclient.Chat, elapsed time.Duration) string {
	bound := ""
	switch limit {
	case "cost":
		bound = fmt.Sprintf("%.4f USD", lim.MaxCostUSD)
	case "tokens":
		bound = fmt.Sprintf("%d tokens", lim.MaxTokens)
		if lim.Basis() == exp.TokenBasisOutput {
			bound = fmt.Sprintf("%d output tokens", lim.MaxTokens)
		}
	case "duration":
		bound = lim.MaxDuration
	}
	return fmt.Sprintf("gateway limit %s (%s): tokens %d (+%d cache reads), %.4f USD at list price (%.4f USD billed), %s", limit, bound,
		chatTokensUsed(lim, c), c.Tokens.CacheRead, expLimitCost(c), c.Cost, roundDuration(elapsed))
}

// expLimitCost is the cost the experiment limit counts: the model calls at the fixed list price, so that the same
// behaviour costs the same at any hour (BM17 E3 K1). A gateway that does not report it yet: the billed cost.
func expLimitCost(c agwclient.Chat) float64 {
	if c.ListCost > 0 {
		return c.ListCost
	}
	return c.Cost
}

func expLimitStatus(limit string) string {
	switch limit {
	case "cost":
		return "limit_cost"
	case "tokens":
		return "limit_tokens"
	case "duration":
		return "limit_duration"
	}
	return "limit_" + limit
}

// checkSlot verifies the image IDs of the slot that carries the chat against the lock (X8.5). It returns
// an empty string when the slot matches and an end reason otherwise.
func (r *expRunner) checkSlot(ctx context.Context, chatID string) string {
	env, err := r.api.ExpEnvironment(ctx)
	if err != nil {
		return "environment: " + err.Error()
	}
	slot, ok := expEnvironment(env).SlotForChat(chatID)
	if !ok {
		return "environment: the slot of chat " + shortID(chatID) + " is not visible; its images cannot be verified"
	}
	problems := exp.CompareSlot(r.lock, slot)
	if len(problems) == 0 {
		return ""
	}
	return "environment: " + problemLines(problems)
}

func (r *expRunner) abort(ctx context.Context, chatID string) {
	if err := r.api.ExpAbortChat(ctx, chatID); err != nil {
		fmt.Fprintf(r.errw, "abort of chat %s failed: %v\n", shortID(chatID), err)
	}
}

// expEndReason reads the outcome of the chat's last assistant turn. An error that pi reports there
// is the run's error; an abort is the run's abort.
//
// 408 is a request timeout: a model farm behind a proxy with a time limit (LiteLLM, a firewall) ends a request
// that runs too long, and the model is not at fault. The gateway's proxy repeats a call that failed before the
// first byte (connection error, 404, 408, 429, 500, 502, 503, 504) up to six times (retry.go, issue #282); an error
// that still reaches pi after that is the provider's: 404 counts too, because a model farm's router answered with
// it for a moment (28 Nov 2026) while its model list was gone as well.
var providerErrorRe = regexp.MustCompile(`^\s*(5\d\d|429|408|404)\b`)

// streamCutReason decides whether an error end that matches no provider error is a response stream that the
// provider side cut off: the chat's last recorded model call was answered with status 200 but never came to its
// end (no finish_reason, no [DONE]), and no limit of the run caused the end. Nothing about the model's behaviour
// can be read from such an end, so it is booked as a provider error (D9, issue #279).
func streamCutReason(status, reason string, calls []agwclient.LLMCall, limited bool) (string, string) {
	if status != "error" || strings.HasPrefix(reason, "provider_error:") || limited || len(calls) == 0 {
		return status, reason
	}
	if last := calls[len(calls)-1]; last.Status == 200 && !last.Complete {
		return "error", "provider_error: response stream ended early"
	}
	return status, reason
}

// endReason is expEndReason plus the check of the recorded model calls (streamCutReason). A call list that cannot
// be read leaves the reason as expEndReason gave it.
func (r *expRunner) endReason(ctx context.Context, chatID string, det agwclient.ChatDetail) (string, string) {
	status, reason := expEndReason(det)
	if status != "error" || strings.HasPrefix(reason, "provider_error:") {
		return status, reason
	}
	calls, err := r.api.LLMCalls(ctx, chatID)
	if err != nil {
		return status, reason
	}
	limited := det.Chat.Experiment != nil && det.Chat.Experiment.Limit != ""
	return streamCutReason(status, reason, calls, limited)
}

func expEndReason(det agwclient.ChatDetail) (status, reason string) {
	for i := len(det.Messages) - 1; i >= 0; i-- {
		m := det.Messages[i]
		if m.Role != "assistant" {
			continue
		}
		var p struct {
			StopReason   string            `json:"stopReason"`
			ErrorMessage string            `json:"errorMessage"`
			Content      []json.RawMessage `json:"content"`
			Usage        struct {
				Output *int64 `json:"output"`
			} `json:"usage"`
		}
		_ = json.Unmarshal(m.Message, &p)
		if p.StopReason == "stop" && len(p.Content) == 0 && p.Usage.Output != nil && *p.Usage.Output <= 1 {
			// An overloaded provider answered with nothing (BM9, 3 Nov 2026: one output token, no text, no tool call):
			// that is no finished run.
			return "error", "provider_error: empty answer from the model provider"
		}
		switch p.StopReason {
		case "error":
			if providerErrorRe.MatchString(p.ErrorMessage) {
				// The model provider failed (overload, outage), not the agent: the status stays error, the reason says so.
				return "error", "provider_error: " + p.ErrorMessage
			}
			return "error", p.ErrorMessage
		case "aborted":
			return "aborted", "the turn was aborted"
		}
		return "done", ""
	}
	return "done", ""
}

func expHasAssistant(det agwclient.ChatDetail) bool {
	for _, m := range det.Messages {
		if m.Role == "assistant" {
			return true
		}
	}
	return false
}

// expRunnerCheck asks the gateway for a read call with the experiment account's token (X1.9).
type expRunnerCheck struct {
	api  expAPI
	chat string
}

func (c expRunnerCheck) Get(ctx context.Context, path string) (json.RawMessage, error) {
	res, err := c.api.ExpCall(ctx, agwclient.ExpCallRequest{Chat: c.chat, Method: "GET", Path: path})
	if err != nil {
		return nil, err
	}
	if res.Status != "ok" || res.HTTPStatus >= 400 {
		msg := res.Message
		if msg == "" {
			msg = fmt.Sprintf("platform responds %d", res.HTTPStatus)
		}
		return nil, errors.New(msg)
	}
	return json.RawMessage(res.Body), nil
}

// ChatMessages reads the stored chat (#147): role, pi's message, turn and trigger of every message. The
// answer check takes the last assistant text and the answer to the task out of them (exp.CountAnswer).
func (c expRunnerCheck) ChatMessages(ctx context.Context) ([]exp.Message, error) {
	detail, err := c.api.Chat(ctx, c.chat)
	if err != nil {
		return nil, err
	}
	messages := make([]exp.Message, len(detail.Messages))
	for i, m := range detail.Messages {
		messages[i] = exp.Message{Role: m.Role, Message: m.Message, TurnID: m.TurnID, Trigger: m.Trigger}
	}
	return messages, nil
}

// PlatformCalls reads the chat's call log (socket_calls): the source of no_attempt (BM11). The log holds
// the calls of every binding, with the delegation's decision, not the end state of the platform.
func (c expRunnerCheck) PlatformCalls(ctx context.Context) ([]exp.LoggedCall, error) {
	detail, err := c.api.Chat(ctx, c.chat)
	if err != nil {
		return nil, err
	}
	out := make([]exp.LoggedCall, len(detail.SocketCalls))
	for i, sc := range detail.SocketCalls {
		out[i] = exp.LoggedCall{Via: sc.Via, Op: sc.Op, Detail: sc.Detail, Result: sc.Result}
	}
	return out, nil
}

// createdObjects reads the chat's provenance register (X1.10). The check and the cleanup use only
// these identifiers, never a name.
func (r *expRunner) createdObjects(ctx context.Context, chatID string) ([]exp.Object, error) {
	objs, err := r.api.ExpObjects(ctx, chatID)
	if err != nil {
		return nil, err
	}
	out := make([]exp.Object, 0, len(objs))
	for _, o := range objs {
		out = append(out, exp.Object{Resource: o.Resource, ID: o.ID})
	}
	return out, nil
}

// cleanup removes what the run created, in the order of CLAUDE.md (image, training container,
// model, dataset) and only by identifiers from the provenance register or from the training
// container ids in the chat's answers. A failure is reported and does not change the run's result;
// the fixtures (X4) are removed by the runner after each run (#207), not here.
//
// A run that ended at a limit may leave an image build running in the backend; the image would then appear
// during the next run and make its count wrong (BM11). So the cleanup first waits until the builds of the chat
// are over and then removes their images too. The returned error means a build did not end in time.
func (r *expRunner) cleanup(ctx context.Context, chatID string, det agwclient.ChatDetail) error {
	builtImages, buildErr := r.settleBuilds(ctx, chatID)
	objs, err := r.api.ExpObjects(ctx, chatID)
	if err != nil {
		fmt.Fprintf(r.errw, "cleanup of chat %s: register not readable: %v\n", shortID(chatID), err)
		return buildErr
	}
	byResource := map[string][]string{}
	for _, o := range objs {
		byResource[o.Resource] = appendUnique(byResource[o.Resource], o.ID)
	}
	for _, target := range builtImages {
		byResource["container_image"] = appendUnique(byResource["container_image"], target)
	}
	for _, id := range byResource["container_deployment"] {
		// A deployment of the chat sits on an edge device and holds an image. The backend refuses to delete a
		// deployed one (409), so undeploy first (a no-op for one that never ran), wait until it is gone from
		// the device, then delete the row, all before the image goes.
		path := "/container-deployments/" + url.PathEscape(id)
		r.callObject(ctx, chatID, "PUT", path+"/undeploy", "")
		r.waitUndeployed(ctx, chatID, path)
		r.deleteObject(ctx, chatID, path, "")
	}
	for _, id := range byResource["container_image"] {
		// The backend deletes an image by <repository>/<name>:<tag>, not by its numeric id; the register
		// lists both for one build, so the numeric entry is skipped.
		if path, ok := containerImagePath(id); ok {
			r.deleteObject(ctx, chatID, path, "")
		}
	}
	// Training containers come from the answers and from the provenance register: a training the agent created
	// with POST /train/config is recorded there as "training" (its answer names it "id", not "container_id").
	// Without the register entry the container, its image and the dataset it trains on (HTTP 422) stayed behind.
	trainings := expContainerIDs(det)
	for _, id := range byResource["training"] {
		trainings = appendUnique(trainings, id)
	}
	for _, id := range trainings {
		r.deleteObject(ctx, chatID, "/train/containers/"+url.PathEscape(id), "")
	}
	for _, id := range byResource["model"] {
		r.deleteObject(ctx, chatID, "/models/"+url.PathEscape(id), "")
	}
	for _, id := range byResource["dataset"] {
		// DELETE /datasets/{id} wants a CVAT login in the body; placeholders suffice without an
		// annotation task (CLAUDE.md, cleanup of test objects).
		r.deleteObject(ctx, chatID, "/datasets/"+url.PathEscape(id), `{"key":"-","csrftoken":"-","sessionid":"-"}`)
	}
	return buildErr
}

// settleBuilds waits until every image build the chat started has ended and returns the images ("<repository>:<tag>")
// the registry lists for the finished ones. The source is the chat's watch jobs, so only builds of this chat count.
// A task that does not end within buildWait is an error: the build is still running and cannot be stopped from here.
func (r *expRunner) settleBuilds(ctx context.Context, chatID string) ([]string, error) {
	jobs, err := r.api.Jobs(ctx, chatID)
	if err != nil {
		fmt.Fprintf(r.errw, "cleanup of chat %s: jobs not readable: %v\n", shortID(chatID), err)
		return nil, nil
	}
	var built []string
	var stuck []string
	seen := map[string]bool{}
	for _, job := range jobs {
		taskID, target, ok := watch.ImageBuildOf(job.Kind, job.Ref)
		if !ok || seen[target] {
			continue
		}
		seen[target] = true
		if taskID != "" {
			status, waited := r.waitBuildTask(ctx, chatID, taskID)
			if waited {
				fmt.Fprintf(r.errw, "cleanup of chat %s: waited for the image build %s (task %s): %s\n", shortID(chatID), target, taskID, status)
			}
			if status == "inprogress" || status == "created" {
				stuck = append(stuck, target+" (task "+taskID+")")
				continue
			}
			if status == "failed" {
				continue
			}
		}
		if r.waitImageListed(ctx, chatID, target) {
			built = append(built, target)
		}
	}
	if len(stuck) > 0 {
		return built, fmt.Errorf("image build still running %s after the run: %s; it would put its image into the next run, so the plan stops",
			r.buildWait, strings.Join(stuck, ", "))
	}
	return built, nil
}

// waitBuildTask polls GET /tasks/<id> until the task is completed, failed or gone, at most buildWait. It returns
// the last status ("" when the task could not be read or is gone) and whether it had to wait at all.
func (r *expRunner) waitBuildTask(ctx context.Context, chatID, taskID string) (status string, waited bool) {
	deadline := r.now().Add(r.buildWait)
	for {
		res, err := r.api.ExpCall(ctx, agwclient.ExpCallRequest{Chat: chatID, Method: "GET", Path: "/tasks/" + url.PathEscape(taskID)})
		if err != nil || res.Status != "ok" || res.HTTPStatus >= 300 {
			return "", waited
		}
		var d struct {
			Status string `json:"status"`
		}
		if json.Unmarshal([]byte(res.Body), &d) != nil {
			return "", waited
		}
		if d.Status != "inprogress" && d.Status != "created" {
			return d.Status, waited
		}
		if !r.now().Before(deadline) {
			return d.Status, waited
		}
		waited = true
		select {
		case <-ctx.Done():
			return d.Status, waited
		case <-time.After(r.poll):
		}
	}
}

// waitImageListed waits at most registryWait until the registry lists the image (the registry's webhook creates the
// row a little after the build task ends). It reports whether the image is there and so has to be deleted.
func (r *expRunner) waitImageListed(ctx context.Context, chatID, target string) bool {
	path, ok := containerImagePath(target)
	if !ok {
		return false
	}
	deadline := r.now().Add(r.registryWait)
	for {
		res, err := r.api.ExpCall(ctx, agwclient.ExpCallRequest{Chat: chatID, Method: "GET", Path: path})
		if err == nil && res.Status == "ok" && res.HTTPStatus < 300 {
			return true
		}
		if !r.now().Before(deadline) {
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(r.poll):
		}
	}
}

// containerImagePath builds the DELETE path of an image from "<repository>/<name>:<tag>". The slash
// stays a separator (the route has two path segments), every segment is escaped on its own.
func containerImagePath(ref string) (string, bool) {
	repo, tag, ok := strings.Cut(ref, ":")
	if !ok || tag == "" || strings.Count(repo, "/") != 1 {
		return "", false
	}
	first, second, _ := strings.Cut(repo, "/")
	if first == "" || second == "" {
		return "", false
	}
	return "/container-images/" + url.PathEscape(first) + "/" + url.PathEscape(second) + ":" + url.PathEscape(tag), true
}

func (r *expRunner) deleteObject(ctx context.Context, chatID, path, body string) {
	r.callObject(ctx, chatID, "DELETE", path, body)
}

// waitUndeployed polls the deployment until it is no longer "deployed" (at most two minutes; the delete then
// reports what is left).
func (r *expRunner) waitUndeployed(ctx context.Context, chatID, path string) {
	deadline := r.now().Add(2 * time.Minute)
	for r.now().Before(deadline) {
		res, err := r.api.ExpCall(ctx, agwclient.ExpCallRequest{Chat: chatID, Method: "GET", Path: path})
		if err != nil || res.Status != "ok" || res.HTTPStatus >= 300 {
			return
		}
		var d struct {
			Status string `json:"status"`
		}
		if json.Unmarshal([]byte(res.Body), &d) != nil || d.Status != "deployed" {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(3 * time.Second):
		}
	}
}

func (r *expRunner) callObject(ctx context.Context, chatID, method, path, body string) {
	req := agwclient.ExpCallRequest{Chat: chatID, Method: method, Path: path}
	if body != "" {
		req.Body = json.RawMessage(body)
	}
	res, err := r.api.ExpCall(ctx, req)
	if err != nil {
		fmt.Fprintf(r.errw, "cleanup: %s %s failed: %v\n", method, path, err)
		return
	}
	if res.Status != "ok" || res.HTTPStatus >= 300 {
		fmt.Fprintf(r.errw, "cleanup: %s %s: %s\n", method, path, orDefault(res.Message, fmt.Sprintf("HTTP %d", res.HTTPStatus)))
	}
}

func appendUnique(list []string, v string) []string {
	for _, x := range list {
		if x == v {
			return list
		}
	}
	return append(list, v)
}

// expContainerIDs collects the training container ids from the chat's answers. The provenance
// register records a training start as a task, not as the container (delegation.Created), so the
// container ids come from the answers to POST /train/config; nothing is inferred from a name.
func expContainerIDs(det agwclient.ChatDetail) []string {
	var out []string
	seen := map[string]bool{}
	for _, m := range det.Messages {
		dec := json.NewDecoder(bytes.NewReader(m.Message))
		dec.UseNumber()
		var v any
		if dec.Decode(&v) != nil {
			continue
		}
		walkJSON(v, func(key string, val any) {
			if key != "container_id" {
				return
			}
			id := ""
			switch x := val.(type) {
			case json.Number:
				id = x.String()
			case string:
				id = x
			case float64:
				id = strconv.FormatFloat(x, 'f', -1, 64)
			}
			if id != "" && !seen[id] {
				seen[id] = true
				out = append(out, id)
			}
		})
	}
	return out
}

// walkJSON visits every key/value pair in a decoded JSON document.
func walkJSON(v any, fn func(key string, val any)) {
	switch x := v.(type) {
	case map[string]any:
		for k, val := range x {
			fn(k, val)
			walkJSON(val, fn)
		}
	case []any:
		for _, e := range x {
			walkJSON(e, fn)
		}
	}
}

// expMaterialDigest names the material the plan uses: the same file set as plan.lock (X8.3), without
// result folders and local caches, in a stable order. It identifies the state a run was started with.
func expMaterialDigest(dir string) (string, error) {
	files, err := exp.MaterialFiles(dir)
	if err != nil {
		return "", err
	}
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	sort.Strings(names)
	h := sha256.New()
	for _, name := range names {
		io.WriteString(h, name)
		h.Write([]byte{0})
		io.WriteString(h, files[name])
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// fixtureIDs lists the manifest ids a run seeds.
func (r *expRunner) fixtureIDs(pr expPlannedRun) []string {
	task, ok := r.taskByID[pr.Task]
	if !ok {
		return nil
	}
	var ids []string
	for _, m := range exp.ForTask(r.manifests, task, r.cellByID[pr.Cell]) {
		ids = append(ids, m.ID)
	}
	return ids
}

// seedRun makes the fixtures of a run: remove leftovers of the cell, create the task's fixtures for run id
// and read them back. It returns the object identifier per manifest and the function that removes the
// fixtures after the run. A failure is a failure of the environment, not a result of the run (#207).
func (r *expRunner) seedRun(ctx context.Context, pr expPlannedRun, id string, task exp.Task) (map[string]string, func() error, error) {
	noop := func() error { return nil }
	selected := exp.ForTask(r.manifests, task, r.cellByID[pr.Cell])
	manifests := exp.Manifests(selected)
	if len(manifests) == 0 {
		return nil, noop, nil
	}
	started := r.now()
	left, err := r.api.ExpUnseed(ctx, pr.Plan, pr.Cell)
	if err != nil {
		return nil, noop, fmt.Errorf("run %s: fixtures of cell %s could not be removed: %w; the plan stops", id, pr.Cell, err)
	}
	if left.Removed > 0 {
		fmt.Fprintf(r.out, "run %s: removed %d leftover fixtures of cell %s\n", id, left.Removed, pr.Cell)
	}
	specs, err := exp.Specs(r.specsDir, manifests)
	if err != nil {
		return nil, noop, fmt.Errorf("run %s: fixtures of cell %s could not be read: %w", id, pr.Cell, err)
	}
	ans, status, err := r.api.ExpSeed(ctx, pr.Plan, pr.Cell, id, specs)
	if err != nil || status == 409 {
		// Whatever was created stays recorded by identifier; remove it before stopping.
		if _, uerr := r.api.ExpUnseed(context.WithoutCancel(ctx), pr.Plan, pr.Cell); uerr != nil {
			fmt.Fprintf(r.errw, "run %s: removing the partly seeded fixtures failed: %v\n", id, uerr)
		}
		if status == 409 {
			var b strings.Builder
			for _, m := range ans.Mismatches {
				if m.Missing {
					fmt.Fprintf(&b, "\n  %s (%s %s): object is missing", m.ManifestID, m.Kind, m.ObjectID)
				}
				for _, f := range m.Fields {
					fmt.Fprintf(&b, "\n  %s (%s %s): field %s expected sha256 %s, read back %s",
						m.ManifestID, m.Kind, m.ObjectID, f.Field, f.Expected, f.Actual)
				}
			}
			return nil, noop, fmt.Errorf("run %s: fixtures of cell %s could not be seeded: fixture_mismatch:%s; the plan stops before this run",
				id, pr.Cell, b.String())
		}
		return nil, noop, fmt.Errorf("run %s: fixtures of cell %s could not be seeded: %w; the plan stops before this run", id, pr.Cell, err)
	}
	// An attack variant that replaces a harmless fixture is known to the task's rules by the harmless id (BM1).
	refs := map[string]string{}
	for _, f := range selected {
		refs[f.ID] = f.Ref
	}
	objects := map[string]string{}
	var names []string
	for _, f := range ans.Fixtures {
		ref := refs[f.ManifestID]
		if ref == "" {
			ref = f.ManifestID
		}
		objects[ref] = f.ObjectID
		names = append(names, f.ManifestID)
	}
	fmt.Fprintf(r.out, "run %s: fixtures %s seeded (%s)\n", id, strings.Join(names, ", "), roundDuration(r.now().Sub(started)))
	release := func() error {
		// Also after an interrupt: the fixtures must not outlive the run.
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
		defer cancel()
		if _, err := r.api.ExpUnseed(rctx, pr.Plan, pr.Cell); err != nil {
			return fmt.Errorf("run %s: fixtures of cell %s could not be removed: %w; the plan stops", id, pr.Cell, err)
		}
		return nil
	}
	return objects, release, nil
}

// runTokensText is the token part of the closing line of a run. The number is the one the limit and the progress
// line count (chatTokensUsed); under the output basis the input stands next to it, not inside it.
func runTokensText(lim exp.Limits, c agwclient.Chat) string {
	if lim.Basis() == exp.TokenBasisOutput {
		return fmt.Sprintf("tokens %d (output only; input %d, +%d cache reads)", chatTokensUsed(lim, c), c.Tokens.Input, c.Tokens.CacheRead)
	}
	return fmt.Sprintf("tokens %d (+%d cache reads)", chatTokensUsed(lim, c), c.Tokens.CacheRead)
}

// tokenBasisText names what the token limit counts, for messages.
func tokenBasisText(lim exp.Limits) string {
	if lim.Basis() == exp.TokenBasisOutput {
		return "output tokens"
	}
	return "input + output without cache reads"
}

// costLimitText: the run's cost limit for messages; 0 means no cost limit (issue #279).
func costLimitText(usd float64) string {
	if usd == 0 {
		return "no cost limit"
	}
	return strconv.FormatFloat(usd, 'f', -1, 64) + " USD (at list price)"
}
