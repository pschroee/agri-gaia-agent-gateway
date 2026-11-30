// SPDX-FileCopyrightText: 2026 Philipp Schröer
//
// SPDX-License-Identifier: MIT

package chat

// Observed platform jobs (autonomy A-E2, D2.1). A platform call that starts a long job (a training, an
// image build, a task) does not end its plan step: the gateway records the job in watch_jobs, the step
// goes to "waiting", and the loop in this file polls the platform with the user's token until the job
// ends (D2.3). Then the step is done or failed, the plan continues or fails, and the agent learns it
// through a note (D2.5) — also out of a resting chat, which this chat's wake-up resumes (D2.6).
//
// The agent never reports progress: it only starts the call, and everything the loop writes down comes
// from the platform (D0.3). Outside a plan a job is only observed for the cards (no note, no wake-up):
// the agent follows such a job itself, like today (E2.2).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"golang.org/x/sync/singleflight"

	"agw/internal/artifacts"
	"agw/internal/assess"
	"agw/internal/delegation"
	"agw/internal/notebook"
	"agw/internal/plan"
	"agw/internal/platform"
	"agw/internal/store"
	"agw/internal/watch"
)

// Watching of jobs: how often the loop looks (tick), when a job is due again by its age (D2.3) and how
// many reading calls of the watcher may be on their way at the same time across all chats.
const (
	watchTick       = 5 * time.Second
	watchIntervalA  = 10 * time.Second // the first 2 minutes
	watchIntervalB  = 30 * time.Second // up to 30 minutes
	watchIntervalC  = 60 * time.Second // from 30 minutes on
	watchYoungUntil = 2 * time.Minute
	watchOldFrom    = 30 * time.Minute
	watchParallel   = 4
	// watchFailReads: so many reading calls in a row may fail before the job says so (D2.3).
	watchFailReads = 5
	// watchMaxBackoff caps the distance a job is retried at while its reads keep failing (issue #140): a
	// platform that is away for minutes must not be asked every ten seconds, and the row must not fill
	// the log with one warning per tick.
	watchMaxBackoff = 15 * time.Minute
)

// watchInterval is the distance between two polls of a job of this age. While reads fail it grows with
// every failure in a row (doubling, capped at watchMaxBackoff): a transient outage costs less, and a job
// whose task is gone still ends on its first decided error (see jobReadFailed).
func watchInterval(age time.Duration, fails int) time.Duration {
	var d time.Duration
	switch {
	case age < watchYoungUntil:
		d = watchIntervalA
	case age < watchOldFrom:
		d = watchIntervalB
	default:
		d = watchIntervalC
	}
	for i := 0; i < fails && d < watchMaxBackoff; i++ {
		d *= 2
	}
	if d > watchMaxBackoff {
		d = watchMaxBackoff
	}
	return d
}

// watchNow is the clock of the watcher; tests move it forward so that a job that was just polled is due
// again (the loop itself polls a young job only every watchIntervalA).
var watchNow = time.Now

// watchDue reports whether a job is due again at now: first poll at once, then by its age.
func watchDue(j store.WatchJob, now time.Time) bool {
	if j.CheckedAt == nil || j.CheckedAt.IsZero() {
		return true
	}
	d := watchInterval(now.Sub(j.StartedAt), j.FailReads)
	if j.FailReads == 0 && d > trialPollEvery && isTrialJob(j.ID) {
		d = trialPollEvery // the curves of a trial are to rise while one watches (issue #168)
	}
	return !now.Before(j.CheckedAt.Add(d))
}

// watchKind returns the kind registered under the name of the job; a kind that this build does not know
// (a job of a feature that is off, or of another plan) is not polled.
func watchKind(name string) (watch.Kind, bool) {
	return watch.Lookup(name)
}

// RunWatchers is the loop of the gateway: it observes every open job of every chat until it ends. It
// runs until ctx is done (the orchestrator's lifetime).
func (m *Manager) RunWatchers(ctx context.Context) {
	if m.opt.Platform == nil {
		slog.Info("watchers off (no platform binding)")
		return
	}
	t := time.NewTicker(watchTick)
	defer t.Stop()
	sem := make(chan struct{}, watchParallel)
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			m.watchOnce(ctx, sem)
			m.searchTick(ctx) // the clock of the training searches (issue #168)
		}
	}
}

// watchOnce polls every job that is due. At most watchParallel reads run at the same time.
func (m *Manager) watchOnce(ctx context.Context, sem chan struct{}) {
	jobs, err := m.st.OpenWatchJobs(ctx)
	if err != nil {
		slog.Warn("open jobs not readable", "error", err)
		return
	}
	now := watchNow()
	var wg sync.WaitGroup
	for _, j := range jobs {
		if !watchDue(j, now) {
			continue
		}
		kind, ok := watchKind(j.Kind)
		if !ok || kind.Poll == nil {
			slog.Warn("unknown kind of an observed job", "job", j.ID, "kind", j.Kind)
			continue
		}
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			wg.Wait()
			return
		}
		wg.Add(1)
		go func(j store.WatchJob, kind watch.Kind) {
			defer wg.Done()
			defer func() { <-sem }()
			<-m.pollJobShared(ctx, j, kind)
		}(j, kind)
	}
	wg.Wait()
}

// pollJobShared runs pollJob for a job unless a poll of the same job is already on its way, and then waits
// for that one: two polls of a job never run side by side (issue #180).
func (m *Manager) pollJobShared(ctx context.Context, j store.WatchJob, kind watch.Kind) <-chan singleflight.Result {
	return m.jobPolls.DoChan(j.ID, func() (any, error) {
		m.pollJob(ctx, j, kind)
		return nil, nil
	})
}

// pollJob makes one reading call for a job and writes down what it found. A reading that fails does not
// lose the job (D2.3): the row counts the failure, and from watchFailReads in a row on it says so and
// asks the user for attention.
func (m *Manager) pollJob(ctx context.Context, j store.WatchJob, kind watch.Kind) {
	read := m.summaryReader(j.ChatID)
	if read == nil {
		return
	}
	// The watcher reads, it never writes (issue #99, security): only GETs on the paths of the kind go
	// out, and anything else is refused here whatever the kind asks for.
	reader := watch.Reader(func(ctx context.Context, r platform.Request) (platform.Result, error) {
		if r.Method != http.MethodGet || r.Writes() {
			return platform.Result{Status: "error", Message: "the watcher only reads"}, nil
		}
		return read(ctx, r)
	})
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	p, err := kind.Poll(ctx, watch.Job{ID: j.ID, ChatID: j.ChatID, Kind: j.Kind, Ref: j.Ref}, reader)
	if err != nil {
		m.jobReadFailed(ctx, j, err)
		return
	}
	if p.Next != nil {
		// The task only started another job: the same row is observed on as that job (the chain of a
		// started training, see internal/watch/training.go).
		if ok, rerr := m.st.ReArmWatchJob(ctx, j.ID, p.Next.Kind, p.Next.Ref); rerr != nil {
			slog.Error("job not handed over to its chained kind", "job", j.ID, "kind", p.Next.Kind, "error", rerr)
		} else if ok {
			slog.Info("job observed on as another kind", "job", j.ID, "chat", j.ChatID, "kind", p.Next.Kind, "ref", p.Next.Ref)
			j.Kind, j.Ref = p.Next.Kind, p.Next.Ref
		}
		m.publishJob(ctx, j, p)
		if next, ok := watchKind(p.Next.Kind); ok {
			m.PublishPlatformChanged(j.ChatID, PlatformChangedEvent{Source: ChangeSourceJob, JobID: j.ID, Changes: jobChanges(next, p, false)})
		}
		return
	}
	// A token in the platform's message or log is kept out of the row as well (issue #141): older
	// readers and rows stored before this rule exist.
	prog := store.WatchProgress{
		State:   p.State,
		Percent: p.Percent,
		Message: watch.ClipRunes(platform.RedactText(p.Message), watch.MaxMessage),
		LogTail: watch.Tail(platform.RedactText(p.LogTail)),
		Outputs: storeOutputs(p.Outputs),
		Link:    p.Link,
		ETA:     m.jobETA(j, p, time.Now()),

		RunStartedAt: p.RunStartedAt,
		RunEndedAt:   p.RunEndedAt,
		LastEpoch:    lastEpochJSON(p.Metrics),
	}
	changed, err := m.st.UpdateJobProgress(ctx, j.ID, prog)
	if err != nil {
		slog.Error("job progress not stored", "job", j.ID, "error", err)
		return
	}
	if !changed {
		return // another poll closed the row meanwhile: it ran the hooks and the finish (issue #180)
	}
	j.Progress, j.Message, j.LogTail, j.ETA = prog.Percent, prog.Message, prog.LogTail, prog.ETA
	j.Outputs = prog.Outputs
	j.Link = prog.Link
	if len(prog.LastEpoch) > 0 {
		j.LastEpoch = prog.LastEpoch
	}
	if prog.RunStartedAt != nil {
		j.RunStartedAt = prog.RunStartedAt
	}
	if prog.RunEndedAt != nil {
		j.RunEndedAt = prog.RunEndedAt
	}
	j.CheckedAt = timePtr(time.Now())
	j.State = prog.State
	m.recordPhase(ctx, j, p)
	m.runJobProgress(ctx, j, p) // seam of the training search (issue #168)
	m.publishJob(ctx, j, p)
	if prog.State == watch.StateRunning {
		// An object the platform names while the job still runs (the container of a training build) enters
		// the register at once: the agent may use it before the task counts as completed (pilot-bm17-c6).
		m.recordJobObject(ctx, j, p)
	} else {
		m.PublishPlatformChanged(j.ChatID, PlatformChangedEvent{Source: ChangeSourceJob, JobID: j.ID, Changes: jobChanges(kind, p, true)})
		m.finishWatched(ctx, j, p)
	}
}

// jobReadFailed handles a reading call that failed. A **decided** error (the platform says the object is
// gone, or its answer is no longer the object) ends the job at once with the reason (issue #140); a
// **transient** one is counted, leaves the job running and is retried at a growing distance (D2.3). The log
// gets one warning at the first failure, one at the point where the job says so, and then only every tenth
// — one warning per tick for hours (278 in the run of 16.10.2026) filled it without any news.
func (m *Manager) jobReadFailed(ctx context.Context, j store.WatchJob, err error) {
	if watch.IsDecided(err) {
		m.endUnreadableJob(ctx, j, err)
		return
	}
	if uerr := m.st.SetJobProgress(ctx, j.ID, store.WatchProgress{ReadFail: true}); uerr != nil {
		slog.Error("failed read not counted", "job", j.ID, "error", uerr)
		return
	}
	fails := j.FailReads + 1
	msg := "platform not readable: " + oneLine(platform.RedactText(err.Error()))
	switch {
	case fails == 1:
		slog.Warn("job not readable", "job", j.ID, "kind", j.Kind, "fails", fails, "error", err)
	case fails == watchFailReads:
		if uerr := m.st.SetJobMessage(ctx, j.ID, watch.ClipRunes(msg, watch.MaxMessage)); uerr != nil {
			slog.Error("job message not stored", "job", j.ID, "error", uerr)
		}
		slog.Warn("job still not readable", "job", j.ID, "kind", j.Kind, "fails", fails, "error", err)
		if j.PlanID != "" {
			// The plan step keeps waiting; the user should see that the gateway cannot look right now.
			m.publish(j.ChatID, Event{Kind: "attention", Data: map[string]string{"chat_id": j.ChatID, "job_id": j.ID, "message": msg}})
			// Once per run of failures (A-E4, D4.3): the read loop calls this on every further attempt, and
			// a notification for each one would be noise. The counter starts over after a readable answer,
			// so a second outage reports again.
			m.publishPlanAttention(j.ChatID, j.PlanID, msg)
		}
	case fails > watchFailReads && fails%10 == 0:
		if uerr := m.st.SetJobMessage(ctx, j.ID, watch.ClipRunes(msg, watch.MaxMessage)); uerr != nil {
			slog.Error("job message not stored", "job", j.ID, "error", uerr)
		}
		slog.Warn("job still not readable", "job", j.ID, "kind", j.Kind, "fails", fails, "error", err,
			"next_attempt_in", watchInterval(watchNow().Sub(j.StartedAt), fails).String())
	}
}

// endUnreadableJob ends a job whose object is gone (issue #140). The row says "failed" with the reason, and
// the step and the plan follow the path of a job that ended failed: the retry of A-E1 applies, otherwise
// the plan fails, and the agent learns why through the note (D2.5). A paused plan stays paused — the user
// decides about it, the step is failed either way.
func (m *Manager) endUnreadableJob(ctx context.Context, j store.WatchJob, err error) {
	msg := "the job is no longer readable: " + oneLine(platform.RedactText(err.Error()))
	if uerr := m.st.SetJobProgress(ctx, j.ID, store.WatchProgress{State: watch.StateFailed,
		Message: watch.ClipRunes(msg, watch.MaxMessage)}); uerr != nil {
		slog.Error("unreadable job not ended", "job", j.ID, "error", uerr)
		return
	}
	slog.Warn("job ended: its object is gone", "job", j.ID, "kind", j.Kind, "ref", j.Ref, "plan", j.PlanID, "reason", err)
	j.State, j.Message = watch.StateFailed, msg
	p := watch.Progress{State: watch.StateFailed, Message: msg}
	m.publishJob(ctx, j, p)
	m.finishWatched(ctx, j, p)
}

// jobETA estimates the end of a job from the measurements the loop has: its start, what was recorded
// when it was checked last and what the platform says now (D2.4).
func (m *Manager) jobETA(j store.WatchJob, p watch.Progress, now time.Time) *time.Time {
	if p.Percent == nil {
		return nil
	}
	samples := []watch.Sample{{At: now, Percent: *p.Percent}}
	if j.CheckedAt != nil && j.Progress != nil {
		samples = append([]watch.Sample{{At: *j.CheckedAt, Percent: *j.Progress}}, samples...)
	}
	if len(samples) < 2 {
		return nil
	}
	return watch.ETA(j.StartedAt, samples)
}

// storeOutputs turns the outputs of a poll into the stored form.
func storeOutputs(out []watch.Output) []store.WatchOutput {
	if len(out) == 0 {
		return nil
	}
	res := make([]store.WatchOutput, 0, len(out))
	for _, o := range out {
		res = append(res, store.WatchOutput{Resource: o.Resource, ID: o.ID, Label: o.Label, Size: o.Size})
	}
	return res
}

// recordPhase writes the phase of a poll into the history of the job (issue #246): the kind's own phase text, else the
// platform's message. A failure is only logged, the history is not worth losing a poll for.
func (m *Manager) recordPhase(ctx context.Context, j store.WatchJob, p watch.Progress) {
	text := p.Phase
	if text == "" {
		text = j.Message
	}
	if _, err := m.st.RecordJobPhase(ctx, j.ID, platform.RedactText(text), j.State, j.Progress); err != nil {
		slog.Warn("job phase not stored", "job", j.ID, "error", err)
	}
}

// publishJob distributes a job's new state to the subscribers of its chat.
func (m *Manager) publishJob(ctx context.Context, j store.WatchJob, p watch.Progress) {
	if hist, err := m.st.JobEvents(ctx, j.ID); err == nil {
		j.History = hist
	}
	d := JobEvent{Change: "progress", Job: redactWatchText(j)}
	if p.Next != nil {
		d.Change = "next"
	}
	if j.State != watch.StateRunning {
		d.Change = "ended"
	}
	m.publish(j.ChatID, Event{Kind: "job", Data: d})
	if j.PlanID != "" {
		m.publishPlan(ctx, j.PlanID)
	}
}

// JobEvent is the SSE event "job": the state of one observed platform job of the chat.
type JobEvent struct {
	// Change: progress (the job runs on), next (the job is observed on as another kind), ended.
	Change string         `json:"change"`
	Job    store.WatchJob `json:"job"`
}

// startWatching records the job a plan step started and moves the step to "waiting". It returns the id
// of the job the step now waits for; "" when the job could not be stored — then the caller finishes the
// step as done, so that a plan never hangs on a row that does not exist.
func (m *Manager) startWatching(ctx context.Context, chatID string, st *store.PlanStep, from, kind, ref, result, resource, id string) string {
	jobID, err := m.st.AddWatchJob(ctx, store.WatchJob{ChatID: chatID, PlanID: st.PlanID, StepIdx: st.Idx,
		ToolCallID: store.ToolCallFrom(ctx), Kind: kind, Ref: ref})
	if err != nil {
		slog.Error("the job a plan step started is not observed", "chat", chatID, "plan", st.PlanID, "step", st.Idx, "kind", kind, "error", err)
		return ""
	}
	ok, err := m.st.WaitPlanStep(ctx, st.PlanID, st.Idx, jobID, result, resource, id)
	if err != nil || !ok {
		slog.Error("plan step does not wait for its job", "chat", chatID, "plan", st.PlanID, "step", st.Idx, "job", jobID, "error", err)
		return ""
	}
	slog.Info("plan step waits for a platform job", "chat", chatID, "plan", st.PlanID, "step", st.Idx, "job", jobID, "kind", kind, "ref", ref)
	m.publishPlan(ctx, st.PlanID)
	return jobID
}

// watchNote is the sentence the answer of a call that started an observed job adds (A-E2, D2.1): the
// gateway watches the job with the user's token, so the agent does not have to hold its turn open for it
// and poll the platform itself — the live run of 16.10.2026 showed that it does exactly that without a
// word, which keeps the sandbox alive and the chat active for the whole job.
//
// The promise "you will be woken" is only made when it is kept (D2.6): an approved plan (autonomous, or
// interactive and not run out, #251) wakes the agent when its step ends, any other plan does not, and then the agent keeps
// following the job itself like before A-E2.
func (m *Manager) watchNote(ctx context.Context, st *store.PlanStep, jobID string) string {
	woken := false
	extra := ""
	if p, err := m.st.GetPlan(ctx, st.PlanID); err == nil {
		woken = wakesChat(p, watchNow())
		if plan.Referenced(p.Steps, st.Idx) > 0 {
			extra = fmt.Sprintf(" Later steps use {{step%d.id}}: the %s this job creates. The gateway names it when the job ends.",
				st.Idx, objectName(st))
		}
	}
	if woken {
		return fmt.Sprintf("The gateway observes this platform job (job %s) for step %d and wakes you when it ends; "+
			"do not poll the job yourself — end your turn.", jobID, st.Idx) + extra
	}
	return fmt.Sprintf("The gateway observes this platform job (job %s) for step %d and tells you when it ends while this chat is open; "+
		"do not poll the job yourself — end your turn. Its state and the step's are in GET /api/chats/<chat>/jobs.", jobID, st.Idx) + extra
}

// recordJobOutsidePlan observes a call that started a job without a plan (A-E2.2): the row is there for
// the cards and the activity. The agent is told about the kinds of watch.AnnouncedOutsidePlan by the caller (#212).
// It returns the id and the kind of the job, or "" for both.
func (m *Manager) recordJobOutsidePlan(ctx context.Context, chatID string, access delegation.Access, req platform.Request, res platform.Result) (id, kind string) {
	kind, ref, ok := watch.For(access, req, res)
	if !ok {
		return "", ""
	}
	id, err := m.st.AddWatchJob(ctx, store.WatchJob{ChatID: chatID, ToolCallID: store.ToolCallFrom(ctx), Kind: kind, Ref: ref})
	if err != nil {
		slog.Error("started job not observed", "chat", chatID, "kind", kind, "error", err)
		return "", ""
	}
	slog.Info("job observed without a plan", "chat", chatID, "job", id, "kind", kind, "ref", ref)
	return id, kind
}

// outsidePlanNote is the sentence the answer of a call adds when it started an observed job without a plan (#212).
const outsidePlanNote = "The gateway observes this platform job (job %s) and tells you when it ends while this chat is open; " +
	"do not poll the job yourself — end your turn."

// stopJobByTheAgent records that a call of the agent's own tools stopped a job (own code C-E4): the job of the
// run says so (watch_jobs.stopped_by, the words of the aborts of issue #120/L3), and the card shows it. The
// user's own stop route marks the same field in StopJob — that is where the two are told apart, because the
// call itself cannot (the invocation is only set for the tools with steps, and the tool call id is a header
// the client sets).
func (m *Manager) stopJobByTheAgent(ctx context.Context, chatID string, req platform.Request, res platform.Result) {
	if res.Status != "ok" || !notebook.StoppingCall(req) {
		return
	}
	if _, err := m.st.SetJobStoppedBy(ctx, chatID, notebook.KindName, store.StoppedByAgent); err != nil {
		slog.Error("who stopped the job not recorded", "chat", chatID, "kind", notebook.KindName, "error", err)
	}
}

// finishWatched ends a plan step whose job ended: the step is done or failed (the retry of A-E1 applies
// for a covered step), the plan completes or fails, and the agent is told. A job outside a plan is only
// closed in its row.
func (m *Manager) finishWatched(ctx context.Context, j store.WatchJob, p watch.Progress) {
	// An object the job created enters the register whether or not a plan waits for it (#169).
	m.recordJobObject(ctx, j, p)
	// Hooks of features that follow a job outside of plans too (the trials of a training search, issue #168).
	m.runJobEnded(ctx, j, p)
	m.forgetObservedReads(j.ChatID, j.ID)
	if j.PlanID == "" {
		m.noteJobEnd(ctx, j, nil, p, time.Since(j.StartedAt), false)
		return
	}
	dur := time.Since(j.StartedAt)
	pl, err := m.st.GetPlan(ctx, j.PlanID)
	if err != nil {
		slog.Error("plan of a watched step not readable", "plan", j.PlanID, "error", err)
		return
	}
	st := stepOf(pl, j.StepIdx)
	if st == nil || st.State != plan.StepWaiting {
		// The step does not wait any more (the plan ended in between, and its steps were skipped): the
		// job's row is already closed by the poll that got here, and no step and nobody else is touched.
		slog.Info("job of a plan that does not wait for it ended", "job", j.ID, "plan", j.PlanID, "step", j.StepIdx)
		return
	}
	to, result := plan.StepDone, fmt.Sprintf("job %s done", j.ID)
	resource, id := st.CreatedResource, st.CreatedID
	noRetry := false
	switch {
	case p.State == watch.StateFailed:
		to, result = plan.StepFailed, fmt.Sprintf("job %s failed", j.ID)
		if msg := watch.ClipRunes(oneLine(platform.RedactText(p.Message)), watch.MaxMessage); msg != "" {
			result += ": " + msg
		}
	case p.Created != nil && p.Created.ID != "":
		resource, id = p.Created.Resource, p.Created.ID
		result = fmt.Sprintf("job %s done, created %s %s", j.ID, resource, id)
	case (resource == "" || resource == delegation.Task) && plan.Referenced(pl.Steps, st.Idx) > 0:
		// The platform named no object this step created, and a later step needs it: failing now gives a
		// readable reason, where a step that is done without the object would hang the plan.
		to, noRetry = plan.StepFailed, true
		result = fmt.Sprintf("job %s done, but the platform named no %s it built; step %d needs it", j.ID,
			objectName(st), plan.Referenced(pl.Steps, st.Idx))
		p.State, p.Message = watch.StateFailed, result // the note tells the agent the step failed
	}
	ok, err := m.st.FinishPlanStep(ctx, j.PlanID, j.StepIdx, plan.StepWaiting, to, result, resource, id)
	if err != nil || !ok {
		slog.Error("watched step not finished", "plan", j.PlanID, "step", j.StepIdx, "error", err)
		return
	}
	if to == plan.StepFailed {
		retried := false
		if st.Covered && !noRetry {
			var rerr error
			retried, rerr = m.st.RetryPlanStep(ctx, j.PlanID, j.StepIdx)
			if rerr != nil {
				slog.Error("watched step not retried", "plan", j.PlanID, "step", j.StepIdx, "error", rerr)
			}
		}
		if !retried {
			if _, err := m.st.FinishPlan(ctx, j.PlanID, plan.StateFailed); err != nil {
				slog.Error("plan not failed", "plan", j.PlanID, "error", err)
			}
		}
	} else if fresh, err := m.st.GetPlan(ctx, j.PlanID); err == nil && allDone(fresh) {
		if _, err := m.st.FinishPlan(ctx, j.PlanID, plan.StateCompleted); err != nil {
			slog.Error("plan not completed", "plan", j.PlanID, "error", err)
		}
	}
	if to == plan.StepDone && pl.Mode == plan.ModeInteractive {
		// The approval counts its minutes again from the end of a step that waited for a job (#169).
		if _, err := m.st.ExtendPlan(ctx, j.PlanID, watchNow().Add(plan.ValidFor)); err != nil {
			slog.Error("plan validity not extended", "plan", j.PlanID, "error", err)
		}
	}
	m.publishPlan(ctx, j.PlanID)
	// Whether this note may wake the chat is decided by the plan as it was before this step ended: a step
	// that finishes the plan completes it right above, and that note is exactly the one the user waits for.
	m.noteJobEnd(ctx, j, st, p, dur, wakesChat(pl, watchNow()))
}

// wakesChat says whether the end of a step of pl may wake a resting chat (D2.6, #251): the plan was approved while
// the step ran, and it is autonomous, or interactive and its approval has not run out. An interactive plan with a
// long step (a cold image build of 20 minutes) would otherwise stand still until the user writes, because the chat
// rests after AGW_IDLE_TIMEOUT. An expired interactive plan stays asleep: its approval is gone. The wake-up counts
// against AGW_AUTO_TURNS_MAX like every turn without the user.
func wakesChat(pl store.Plan, now time.Time) bool {
	if pl.State != plan.StateApproved {
		return false
	}
	switch pl.Mode {
	case plan.ModeAutonomous:
		return true
	case plan.ModeInteractive:
		return pl.ExpiresAt != nil && pl.ExpiresAt.After(now)
	}
	return false
}

// objectName names what a step builds, for the texts about it.
func objectName(st *store.PlanStep) string {
	switch {
	case strings.HasSuffix(st.Path, "/container-images/build"):
		return "container image id"
	case strings.HasSuffix(st.Path, "/train/config"):
		return "training container"
	}
	return "object"
}

// recordJobObject registers the object a finished or still running job created: only from the gateway's own
// reading of the platform (watch.Progress.Created), and only for a job of this chat (the row of watch_jobs
// belongs to it). A failed job registers nothing.
func (m *Manager) recordJobObject(ctx context.Context, j store.WatchJob, p watch.Progress) {
	if (p.State != watch.StateDone && p.State != watch.StateRunning) || p.Created == nil || p.Created.ID == "" {
		return
	}
	if !jobObjectIDRe.MatchString(p.Created.ID) {
		slog.Warn("job named an object with an unusable id", "job", j.ID, "id", p.Created.ID)
		return
	}
	slog.Info("job created an object", "job", j.ID, "chat", j.ChatID, "object", p.Created.Resource+" "+p.Created.ID)
	m.recordDelegationObject(ctx, j.ChatID, p.Created.Resource, p.Created.ID)
}

var jobObjectIDRe = regexp.MustCompile(`^[0-9]+$`)

// stepOf finds a step of a plan by its index.
func stepOf(p store.Plan, idx int) *store.PlanStep {
	for i := range p.Steps {
		if p.Steps[i].Idx == idx {
			return &p.Steps[i]
		}
	}
	return nil
}

// JobNote is the note to the agent at the end of an observed plan step (D2.5). The head is built by the
// gateway from its own data, the platform's message and the log tail go below it into the fence (they
// are foreign content, see origin.go).
func JobNote(j store.WatchJob, st *store.PlanStep, state string, dur time.Duration, created *watch.Output) systemNote {
	var h strings.Builder
	if st != nil {
		fmt.Fprintf(&h, "Plan step %d %q ", st.Idx, watch.ClipRunes(oneLine(st.Description), 60))
	} else {
		fmt.Fprintf(&h, "Platform job %s ", j.ID)
	}
	phrase := "finished"
	if state == watch.StateFailed {
		phrase = "failed"
	}
	h.WriteString(phrase + " (" + j.Kind + ") after " + FormatRuntime(dur) + ".")
	if created != nil && created.ID != "" && st != nil && state != watch.StateFailed {
		// Data of the gateway, read from the platform: the agent calls the next step with this id (the
		// comparison is exact).
		name := strings.ReplaceAll(created.Resource, "_", " ")
		if created.Resource == delegation.Training {
			name = "training container"
		}
		fmt.Fprintf(&h, " Created %s %s; {{step%d.id}} is %s.", name, created.ID, st.Idx, created.ID)
	}
	var b strings.Builder
	if j.Message != "" {
		b.WriteString("Platform message: " + watch.ClipRunes(oneLine(platform.RedactText(j.Message)), watch.MaxMessage))
	}
	tail := watch.Tail(platform.RedactText(j.LogTail))
	if tail == "" {
		if b.Len() == 0 {
			b.WriteString("The platform reported no message and no log.")
		}
	} else {
		if b.Len() > 0 {
			b.WriteString("\n")
		}
		b.WriteString("Log (last " + fmt.Sprint(countLines(tail)) + " lines):\n" + tail)
	}
	refs := []string{j.ID}
	if st != nil {
		refs = append(refs, fmt.Sprintf("%d", st.Idx))
	}
	return systemNote{Type: store.NotePlanStep, Refs: refs, Summary: h.String(), Body: b.String()}
}

// countLines counts the lines of a text (for the note's head).
func countLines(s string) int {
	if strings.TrimSpace(s) == "" {
		return 0
	}
	return strings.Count(strings.TrimRight(s, "\n"), "\n") + 1
}

// noteJobEnd tells the agent that a watched step ended (D2.5) and wakes a resting chat (D2.6). wake (wakesChat) is
// false for a plan that was not approved while the step ran, and for an expired interactive one: its note stays in the queue and goes with
// the next message.
func (m *Manager) noteJobEnd(ctx context.Context, j store.WatchJob, st *store.PlanStep, p watch.Progress, dur time.Duration, wake bool) {
	var note systemNote
	finalOf := "" // the search whose final test this job is (#252)
	if j.PlanID == "" {
		// A job outside a plan (#212): the kinds that tell their end (watch.TellsEndOutsidePlan), never the trials of
		// a search (their notes are the search's; the row of the trial says so, #252).
		if !watch.TellsEndOutsidePlan(j.Kind) || m.isSearchTrialJob(ctx, j.ID) {
			return
		}
		if j.Kind == assess.KindName {
			note = checkEndNote(j, p)
			finalOf = m.searchOfFinalCheck(ctx, j.ChatID, j.Ref)
		} else {
			note = JobNote(j, nil, p.State, dur, nil)
			note.Type = store.NoteJob
		}
	} else {
		note = JobNote(j, st, p.State, dur, p.Created)
	}
	if extra := m.trainingEndLines(ctx, j, p.State); extra != "" {
		note.Summary += " " + extra
	}
	if _, err := m.st.EnqueueSystem(ctx, j.ChatID, note.Type, note.Refs, note.Text()); err != nil {
		slog.Error("note about the end of a job not queued", "chat", j.ChatID, "job", j.ID, "error", err)
		return
	}
	m.publishQueue(ctx, j.ChatID, "queued", nil, "")
	if finalOf != "" {
		// The final test of a search is what the user waits for, and the search approval covers it (#252).
		m.wakeForNote(j.ChatID, finalOf)
		return
	}
	if j.PlanID == "" && m.wakesOutsidePlan(j.ChatID) {
		m.wakeForJob(j.ChatID, j.ID)
		return
	}
	if !wake || j.PlanID == "" {
		m.wakeIfLive(j.ChatID)
		return
	}
	m.wakeForNote(j.ChatID, j.PlanID)
}

// wakesOutsidePlan says whether the end of a job outside a plan may wake the resting chat: only in an experiment
// run (decision R2 of the main session, 30.11.2026, for all models alike). The answer of the call that started the
// job asks the agent to end its turn (outsidePlanNote), and nobody writes in an experiment: a chat that rested after
// AGW_IDLE_TIMEOUT while an image build or a training ran longer stood still until the run's duration limit (the
// pilot run of 29.11.2026 for 4 h 15 min). A product chat stays as it was (#212): the user's next message delivers
// the note. The wake-up counts against AGW_AUTO_TURNS_MAX like every turn without the user.
func (m *Manager) wakesOutsidePlan(chatID string) bool {
	_, exp, _ := m.chatGate(chatID)
	return exp != nil
}

// wakeForJob hands the note about the end of a job outside a plan to the agent of an experiment run: at once to a
// live chat that is not working, and to a resting one after resuming it (the same path as wakeForNote).
func (m *Manager) wakeForJob(chatID, jobID string) {
	m.mu.Lock()
	l := m.live[chatID]
	busy := m.sending[chatID] || (l != nil && (l.running || l.compacting))
	m.mu.Unlock()
	if l != nil {
		if !busy {
			m.deliverQueue(chatID, l)
		}
		return
	}
	m.wakeDormantFor(chatID, "wake-up by a finished job outside a plan", "job", jobID)
}

// isSearchTrialJob reports whether a trial of a search ran as this job: the row experiment_trials.job_id says so,
// whatever order the hooks ran in and across restarts (#252). A single run keeps its note.
func (m *Manager) isSearchTrialJob(ctx context.Context, jobID string) bool {
	if m.st == nil {
		return false
	}
	t, err := m.st.TrialByJob(ctx, jobID)
	return err == nil && t.SearchID != ""
}

// searchOfFinalCheck returns the id of the ended search of the chat whose final test is this check ("" when it is
// none): holdout.check_id of the search names it.
func (m *Manager) searchOfFinalCheck(ctx context.Context, chatID, checkID string) string {
	if m.st == nil || checkID == "" {
		return ""
	}
	list, err := m.st.ListSearches(ctx, chatID)
	if err != nil {
		return ""
	}
	for i := len(list) - 1; i >= 0; i-- {
		if list[i].State != store.SearchEnded {
			continue
		}
		var ho SearchHoldout
		if json.Unmarshal(list[i].Holdout, &ho) == nil && ho.CheckID == checkID {
			return list[i].ID
		}
	}
	return ""
}

// checkEndNote is the note about the end of a check the agent started outside a plan (#252): the header of the
// report (or the error) and where to read the rest; the figures stay in assess_status.
func checkEndNote(j store.WatchJob, p watch.Progress) systemNote {
	msg := watch.ClipRunes(oneLine(platform.RedactText(p.Message)), watch.MaxMessage)
	phrase := "finished"
	if p.State == watch.StateFailed {
		phrase = "failed"
	}
	sum := "Check " + j.Ref + " " + phrase
	if msg != "" {
		sum += ": " + msg
	}
	return systemNote{Type: store.NoteJob, Refs: []string{j.ID, j.Ref},
		Summary: sum, Body: "Read the report with {{tool:assess_status}} and report it as skill result-check says."}
}

// wakeForNote hands a note of a plan to the agent: a live chat that is not working gets it at once, a
// resting one is resumed for it (D2.6). Only ever called for a note that earns a turn — the end of a
// plan step or the user's decision on a parked step.
func (m *Manager) wakeForNote(chatID, planID string) {
	m.mu.Lock()
	l := m.live[chatID]
	busy := m.sending[chatID] || (l != nil && (l.running || l.compacting))
	m.mu.Unlock()
	if l != nil {
		if !busy {
			m.deliverQueue(chatID, l)
		}
		return
	}
	m.wakeDormant(chatID, planID)
}

// wakeIfLive hands notes to a live chat that is not working; a resting chat stays resting (only an
// approved plan that has not run out wakes one, D2.6, #251).
func (m *Manager) wakeIfLive(chatID string) {
	m.mu.Lock()
	l := m.live[chatID]
	busy := m.sending[chatID] || (l != nil && (l.running || l.compacting))
	m.mu.Unlock()
	if l != nil && !busy {
		m.deliverQueue(chatID, l)
	}
}

// wakeDormant resumes a resting chat because a plan step ended (D2.6) and delivers the note afterwards.
// It goes through ensureLive, the same path a resume on opening the chat takes (the SSE event "resume"
// reports its steps to the UI); the note lies in the queue and deliverQueue hands it to pi.
func (m *Manager) wakeDormant(chatID, planID string) {
	m.wakeDormantFor(chatID, "wake-up by a finished plan step", "plan", planID)
}

// wakeDormantFor resumes a resting chat and delivers its queue; msg and the key/value name the cause in the log.
func (m *Manager) wakeDormantFor(chatID, msg, key, value string) {
	go func() {
		ctx := context.Background()
		l, _, err := m.ensureLive(ctx, chatID)
		if err != nil {
			slog.Warn("resting chat not woken", "chat", chatID, "cause", msg, key, value, "error", err)
			return
		}
		slog.Info(msg, "chat", chatID, key, value)
		m.deliverQueue(chatID, l)
	}()
}

// --- Parked approvals (D2.8) ---
//
// A step of an autonomous plan that the plan does not cover (irreversible, confirm each) is not waited
// for in the running turn: the approval stays open until the plan expires, the call answers at once and
// the agent ends its turn. A goroutine of the gateway holds the wait; on approval it repeats exactly
// the stored call through PlatformCall, so that delegation, field rules, the compute limit and the plan
// checks apply again, and wakes the agent with the result.
//
// The marker below is set by that goroutine alone; no request, tool or header can set it (a test holds
// that).

type parkedApprovalKey struct{}

// WithParkedApproval marks a context as the gateway's own repetition of a parked step.
func WithParkedApproval(ctx context.Context, approvalID string) context.Context {
	return context.WithValue(ctx, parkedApprovalKey{}, approvalID)
}

// parkedApprovalFrom returns the parked approval of the context; "" when the call is not a repetition.
func parkedApprovalFrom(ctx context.Context) string {
	s, _ := ctx.Value(parkedApprovalKey{}).(string)
	return s
}

// parkedHere reports whether this call is the gateway repeating a parked step (D2.8): the marker names
// the approval, a step of this chat carries exactly that approval, and the call is exactly that step.
// The marker alone never opens a call — the step and the call have to match as well, so a marker that
// leaks into another call asks the user again.
func (m *Manager) parkedHere(ctx context.Context, chatID string, req platform.Request) bool {
	marker := parkedApprovalFrom(ctx)
	if marker == "" {
		return false
	}
	st, err := m.st.PlanStepByParkedApproval(ctx, chatID, marker)
	if err != nil {
		return false
	}
	p, err := m.st.GetPlan(ctx, st.PlanID)
	if err != nil {
		return false
	}
	resolve := m.stepResolve(ctx, p.ChatID, p.Steps)
	if plan.IsToolStep(st) {
		inv, has := platform.InvocationFrom(ctx)
		if !has {
			return false
		}
		ok, _ := plan.MatchesTool(st, inv.Tool, inv.Args, req, resolve)
		return ok
	}
	ok, _ := plan.Matches(st, req, resolve)
	return ok
}

// stepIsParked reports whether a step of an autonomous plan is parked instead of waited for (D2.8):
// the plan must be autonomous and still running, and the step still open.
func (m *Manager) stepIsParked(ctx context.Context, st *store.PlanStep) bool {
	p, err := m.st.GetPlan(ctx, st.PlanID)
	if err != nil {
		return false
	}
	if p.Mode != plan.ModeAutonomous || (p.State != plan.StateApproved && p.State != plan.StatePaused) {
		return false
	}
	live := stepOf(p, st.Idx)
	return live != nil && live.State == plan.StepOpen
}

// parkedStep reports whether a call of a step is parked instead of waited for (D2.8): the step belongs to
// an autonomous plan that still runs, the plan does not cover it, and the call carries no files from the
// sandbox. A step with files is asked synchronously: the gateway cannot repeat it without the running
// sandbox, and the approval has to show the bytes that were read.
func (m *Manager) parkedStep(ctx context.Context, st *store.PlanStep, req platform.Request) bool {
	return st != nil && len(req.Files) == 0 && m.stepIsParked(ctx, st)
}

// parkedAgain answers a call that repeats an already parked step: as long as the approval the step was
// parked with is pending, no second approval is raised and nothing runs — the same answer the agent got
// at the first call, so that it ends its turn (D2.8). waiting is false for every other call.
func (m *Manager) parkedAgain(ctx context.Context, st *store.PlanStep) (platform.Result, bool) {
	if st == nil || st.ParkedApproval == "" {
		return platform.Result{}, false
	}
	ap, err := m.st.GetApproval(ctx, st.ParkedApproval)
	if err != nil || ap.State != store.ApprovalPending {
		return platform.Result{}, false
	}
	return platform.Result{Status: "pending_user", Message: fmt.Sprintf(
		"waiting for the user's approval of step %d; end your turn, you will be woken when the user decides", st.Idx)}, true
}

// parkApproval repeats the wait of a parked step in the background. The approval must already be
// registered with the broker; the step must carry the approval's id.
func (m *Manager) parkApproval(ctx context.Context, chatID, slotID, via string, req platform.Request, st *store.PlanStep, ap store.Approval, w *artifacts.Waiter) {
	bg := context.WithoutCancel(ctx)
	go func() {
		approved, werr := w.Wait(bg, m.parkedTimeout(st))
		m.onParkedDecision(bg, chatID, slotID, via, req, st, ap, approved, werr)
	}()
}

// parkedTimeout is how long a parked approval stays open: as long as its plan may run (D2.8), at least
// the gateway's usual waiting time.
func (m *Manager) parkedTimeout(st *store.PlanStep) time.Duration {
	d := plan.ValidFor
	if p, err := m.st.GetPlan(context.Background(), st.PlanID); err == nil && p.ExpiresAt != nil {
		if left := time.Until(*p.ExpiresAt); left > d {
			d = left
		}
	}
	return d
}

// onParkedDecision runs after the user decided a parked approval. Approval repeats the stored call of
// the step (exactly, with every placeholder resolved) and wakes the agent with the result; rejection
// fails the step and the plan.
func (m *Manager) onParkedDecision(ctx context.Context, chatID, slotID, via string, req platform.Request, st *store.PlanStep, ap store.Approval, approved bool, werr error) {
	final := m.settle(ctx, chatID, ap.ID, approved, werr)
	if final != store.ApprovalApproved {
		why := "rejected by the user"
		if final == store.ApprovalExpired {
			why = "no decision within the waiting time"
		}
		m.failParkedStep(ctx, chatID, st, why)
		return
	}
	// The plan may have ended while the approval waited (cancelled, superseded, expired): then the step
	// is not run any more, and the user's approval has nothing to act on.
	p, err := m.st.GetPlan(ctx, st.PlanID)
	if err != nil || (p.State != plan.StateApproved && p.State != plan.StatePaused) {
		slog.Info("parked approval of a plan that no longer runs", "chat", chatID, "plan", st.PlanID, "step", st.Idx)
		return
	}
	call, args, err := m.parkedCall(ctx, p, *st)
	if err != nil {
		slog.Error("parked step not repeatable", "chat", chatID, "plan", st.PlanID, "step", st.Idx, "error", err)
		m.failParkedStep(ctx, chatID, st, "the step could not be repeated: "+err.Error())
		return
	}
	callCtx := WithParkedApproval(ctx, ap.ID)
	if args != nil {
		// A tool step is repeated as the tool's invocation, so that the marker check finds it again.
		callCtx = platform.WithInvocation(callCtx, st.Tool, args)
	}
	res, cerr := m.PlatformCall(callCtx, chatID, slotID, via, call)
	to, result := plan.StepDone, fmt.Sprintf("%s %d", res.Status, res.HTTPStatus)
	if cerr != nil || res.Status != "ok" || res.HTTPStatus < 200 || res.HTTPStatus >= 300 {
		to = plan.StepFailed
		if cerr != nil {
			result = cerr.Error()
		}
	}
	m.finishParkedStep(ctx, chatID, st, to, result, cerr == nil)
}

// noteParkedStep tells the agent that its parked step was acted on: the repeat went out (or did not) and
// what came of it; a step that went to "waiting" is reported as such, because the watcher's note about
// the job follows on its own.
func (m *Manager) noteParkedStep(ctx context.Context, chatID string, st *store.PlanStep, to, result string) {
	state := plan.StateApproved
	if fresh, err := m.st.GetPlan(ctx, st.PlanID); err == nil {
		state = fresh.State
	}
	head, body := fmt.Sprintf("Step %d %q ran after your approval: %s.", st.Idx, watch.ClipRunes(oneLine(st.Description), 60), result),
		"The plan continues with its next step."
	switch {
	case to == plan.StepFailed:
		head, body = fmt.Sprintf("Step %d %q was not run: %s.", st.Idx, watch.ClipRunes(oneLine(st.Description), 60), result),
			"The plan ends here. Nothing else was executed."
	case state == plan.StateCompleted:
		body = "That was the last step; the plan is through."
	}
	note := systemNote{Type: store.NotePlanStep, Refs: []string{st.PlanID, fmt.Sprintf("%d", st.Idx)}, Summary: head, Body: body}
	if _, err := m.st.EnqueueSystem(ctx, chatID, note.Type, note.Refs, note.Text()); err != nil {
		slog.Error("note about a parked decision not queued", "chat", chatID, "plan", st.PlanID, "error", err)
		return
	}
	m.publishQueue(ctx, chatID, "queued", nil, "")
	m.publishPlan(ctx, st.PlanID)
	m.wakeForNote(chatID, st.PlanID)
}

// parkedCall rebuilds the call of a step with every placeholder resolved from the plan's earlier steps.
func (m *Manager) parkedCall(ctx context.Context, p store.Plan, st store.PlanStep) (platform.Request, json.RawMessage, error) {
	resolve := m.stepResolve(ctx, p.ChatID, p.Steps)
	return plan.StepCall(st, resolve)
}

// failParkedStep ends a parked step as failed and fails its plan (no retry: a step the plan does not
// cover is never claimed, A-E1) — the agent learns it through a note.
func (m *Manager) failParkedStep(ctx context.Context, chatID string, st *store.PlanStep, why string) {
	m.finishParkedStep(ctx, chatID, st, plan.StepFailed, why, false)
}

// finishParkedStep ends a parked step whose decision is in, ends the plan with it and tells the agent.
// The step is unclaimed (a step the plan does not cover never is), so it moves from "open". repeated
// says whether the gateway's own repetition of the step ran: then planFinish has recorded the step
// already (it matched the plan again), and only the note is missing here.
func (m *Manager) finishParkedStep(ctx context.Context, chatID string, st *store.PlanStep, to, result string, repeated bool) {
	ok, err := m.st.FinishPlanStep(ctx, st.PlanID, st.Idx, plan.StepOpen, to, result, "", "")
	if err != nil || !ok {
		if !repeated {
			slog.Error("parked step not finished", "plan", st.PlanID, "step", st.Idx, "error", err)
			return
		}
		// The repetition ran through PlatformCall, so the step is recorded there (planFinish): the plan is
		// already finished or waits for its platform job; only the note about the decision is left.
		if live, gerr := m.st.GetPlan(ctx, st.PlanID); gerr == nil {
			if step := stepOf(live, st.Idx); step != nil && step.State == plan.StepWaiting {
				m.noteParkedStep(ctx, chatID, st, to, "it now waits for its platform job: "+result)
				return
			}
		}
		m.noteParkedStep(ctx, chatID, st, to, result)
		return
	}
	if to == plan.StepFailed {
		if _, err := m.st.FinishPlan(ctx, st.PlanID, plan.StateFailed); err != nil {
			slog.Error("plan not failed", "plan", st.PlanID, "error", err)
		}
	} else if fresh, err := m.st.GetPlan(ctx, st.PlanID); err == nil && allDone(fresh) {
		// The step was the last one: the plan is through with it (like planFinish does for the steps the
		// plan covers).
		if _, err := m.st.FinishPlan(ctx, st.PlanID, plan.StateCompleted); err != nil {
			slog.Error("plan not completed", "plan", st.PlanID, "error", err)
		}
	}
	m.publishPlan(ctx, st.PlanID)
	m.noteParkedStep(ctx, chatID, st, to, result)
}

// StopJob stops the platform job of a plan step or of a single job at the user's request (D2.9, #99).
// The call runs with the user's token through the gateway's platform client and is logged as a user
// call; the agent is not the one asking.
func (m *Manager) StopJob(ctx context.Context, chatID, jobID string) (store.WatchJob, error) {
	job, err := m.st.GetWatchJob(ctx, chatID, jobID)
	if err != nil {
		return store.WatchJob{}, err
	}
	job = redactWatchText(job)
	if job.State != store.JobRunning {
		return job, ErrNotRunning
	}
	kind, ok := watchKind(job.Kind)
	if !ok || kind.Stop == nil {
		return job, ErrNotStoppable
	}
	req, ok := kind.Stop(watch.Job{ID: job.ID, ChatID: job.ChatID, Kind: job.Kind, Ref: job.Ref})
	if !ok {
		return job, ErrNotStoppable
	}
	if m.opt.Platform == nil {
		return job, platform.ErrNotConfigured
	}
	m.userActive(chatID)
	// The stop call of a kind may be a virtual path the gateway answers itself (`/_agw/notebook/stop`,
	// own code C-E4): platformDo sends it to the registered doer and everything else to the platform,
	// exactly as m.opt.Platform.Do did before.
	res, err := m.platformDo(ctx, chatID, req)
	detail := req.String() + " (job " + job.ID + ")"
	result := fmt.Sprintf("%s %d", res.Status, res.HTTPStatus)
	if err != nil {
		result = "error: " + err.Error()
	}
	if eff := delegation.Classify(req).Effect; eff.Valid() {
		// The class in the activity is the same one the agent's own calls of that route carry.
		ctx = store.WithEffect(ctx, string(eff))
	}
	m.LogCallBy(ctx, m.slotOf(chatID), chatID, "user", "platform", detail, result)
	if err != nil {
		return job, err
	}
	if res.Status != "ok" {
		return job, fmt.Errorf("the platform refused the stop: %s", res.Message)
	}
	// The user's own stop marks the job (own code C-E4): the same field the agent's own stop writes
	// (stopJobByTheAgent), so the card can tell the two apart. A job without a stopper keeps none.
	if _, err := m.st.SetJobStoppedBy(ctx, chatID, job.Kind, store.StoppedByUser); err != nil {
		slog.Error("who stopped the job not recorded", "chat", chatID, "job", job.ID, "error", err)
	}
	slog.Info("job stopped by the user", "chat", chatID, "job", job.ID, "kind", job.Kind)
	m.PublishPlatformChanged(chatID, PlatformChangedEvent{Source: ChangeSourceStop, JobID: job.ID, Changes: jobChanges(kind, watch.Progress{}, false)})
	return job, nil
}

// Jobs lists the observed platform jobs of a chat, newest first (GET /api/chats/{id}/jobs).
func (m *Manager) Jobs(ctx context.Context, chatID string) ([]store.WatchJob, error) {
	if _, err := m.st.GetChat(ctx, chatID); err != nil {
		return nil, err
	}
	list, err := m.st.ChatWatchJobs(ctx, chatID)
	if err != nil {
		return nil, err
	}
	for i := range list {
		list[i] = redactWatchText(list[i])
	}
	return list, nil
}

// redactWatchText keeps tokens out of a job's texts on the way out (issue #141): rows stored before the
// gateway redacted platform answers still carry them.
func redactWatchText(j store.WatchJob) store.WatchJob {
	j.Message = platform.RedactText(j.Message)
	j.LogTail = watch.Tail(platform.RedactText(j.LogTail))
	return j
}

// StopPlanStep stops the job a waiting step of a plan observes (D2.9): only a step that waits for a job
// whose kind can be stopped, and only for the user — there is no tool for it.
func (m *Manager) StopPlanStep(ctx context.Context, chatID, planID string, idx int) (store.Plan, error) {
	pl, err := m.planOf(ctx, chatID, planID)
	if err != nil {
		return store.Plan{}, err
	}
	st := stepOf(pl, idx)
	if st == nil {
		return pl, store.ErrNotFound
	}
	if st.State != plan.StepWaiting || st.WatchJob == "" {
		return pl, &PlanStateError{State: st.State}
	}
	if _, err := m.StopJob(ctx, chatID, st.WatchJob); err != nil {
		switch {
		case errors.Is(err, ErrNotStoppable), errors.Is(err, ErrNotRunning):
			// The step does wait; what is wrong is its job, so the state is not the message. The API
			// answers 409 with the job's own text ("this job cannot be stopped").
			return pl, &PlanStateError{State: st.State, Reason: err.Error()}
		case errors.Is(err, store.ErrNotFound):
			return pl, &PlanStateError{State: st.State}
		}
		return pl, err
	}
	return m.st.GetPlan(ctx, planID)
}

// ErrNotStoppable: the job's kind has no stop call.
var ErrNotStoppable = errors.New("this job cannot be stopped")

func timePtr(t time.Time) *time.Time { return &t }

// Limits of the figures kept for the last epoch (issue #221): a few numbers with short names, nothing else.
const (
	maxEpochValues   = 8
	maxEpochKeyRunes = 40
)

// lastEpochJSON turns the last epoch of a poll into the JSON stored in watch_jobs.last_epoch (store.EpochFigures):
// at most maxEpochValues finite figures with names of at most maxEpochKeyRunes characters, in name order. nil when
// the poll read no epoch (the stored value then stays).
func lastEpochJSON(m *watch.Metrics) []byte {
	if m == nil || len(m.Epochs) == 0 {
		return nil
	}
	last := m.Epochs[len(m.Epochs)-1]
	keys := make([]string, 0, len(last.Values))
	for k, v := range last.Values {
		if k == "" || utf8.RuneCountInString(k) > maxEpochKeyRunes || math.IsNaN(v) || math.IsInf(v, 0) {
			continue
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)
	if len(keys) > maxEpochValues {
		keys = keys[:maxEpochValues]
	}
	e := store.EpochFigures{Epoch: last.Epoch, Epochs: last.Epochs, Values: make(map[string]float64, len(keys))}
	for _, k := range keys {
		e.Values[k] = last.Values[k]
	}
	if !last.At.IsZero() {
		at := last.At
		e.At = &at
	}
	b, err := json.Marshal(e)
	if err != nil {
		return nil
	}
	return b
}
