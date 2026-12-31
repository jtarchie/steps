package agent

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/adk/v2/model"
	"google.golang.org/genai"

	"github.com/jtarchie/steps/internal/config"
	"github.com/jtarchie/steps/internal/events"
	"github.com/jtarchie/steps/internal/redact"
	"github.com/jtarchie/steps/internal/store"
	"github.com/jtarchie/steps/internal/store/sqlite"
)

// askFixture is one ask_user call's worth of world: a store with a live run to
// record against, and the env the tool reads its run identity from.
type askFixture struct {
	store store.Store
	env   toolEnv
	ctx   context.Context //nolint:containedctx // the run identity is a context value; every call in a case shares it
}

func newAskFixture(t *testing.T) *askFixture {
	t.Helper()

	st, err := sqlite.OpenStore(filepath.Join(t.TempDir(), "state.db"), "test")
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}

	t.Cleanup(func() { _ = st.Close() })

	ctx := events.WithRunID(t.Context(), "run-1")

	err = st.StartRun(ctx, store.NewRun{ID: "run-1", JobName: "release-note", Workspace: "/tmp/ws"})
	if err != nil {
		t.Fatalf("StartRun: %v", err)
	}

	return &askFixture{
		store: st,
		ctx:   ctx,
		env: toolEnv{ask: askEnv{
			st: st, jobName: "release-note", agentName: "writer", state: &askState{},
		}},
	}
}

// ask runs one ask_user call against the fixture.
func (f *askFixture) ask(grant askGrant, question string, options ...string) map[string]any {
	args := map[string]any{askUserQuestionArg: question}
	if len(options) > 0 {
		args[askUserOptionsArg] = options
	}

	return grant.ask(f.ctx, args, f.env)
}

// impatient is a grant that gives up immediately, so a test about what happens
// when nobody answers does not spend the wait waiting.
func impatient(defaultAnswer string) askGrant {
	return askGrant{defaultAnswer: defaultAnswer, wait: time.Millisecond}
}

// TestAskUserPutsNothingToAHeadlessTerminal: a daemon's questions are answered in the browser, and a prompt nobody can see would still be reading its stdin.
func TestAskUserPutsNothingToAHeadlessTerminal(t *testing.T) {
	t.Parallel()

	for _, headless := range []bool{false, true} {
		fixture := newAskFixture(t)

		var prompted atomic.Bool

		fixture.env.ask.prompt = func(context.Context, store.Question) (string, bool) {
			prompted.Store(true)

			return "typed", true
		}
		fixture.ctx = events.WithOutput(fixture.ctx, events.Output{Headless: headless})

		// The prompter answers at once, so its wait only has to outlast a loaded scheduler (#257). Headless expires on the second poll (askUserPollInterval) for any wait under it; the wait is only a stray prompter's head start, and the flag catches one the deadline beat.
		want, wait := "typed", 30*time.Second
		if headless {
			want, wait = "fallback", time.Second
		}

		result := fixture.ask(askGrant{defaultAnswer: "fallback", wait: wait}, "Ship it?")

		if result["answer"] != want {
			t.Errorf("headless=%v: answer = %v, want %q", headless, result, want)
		}

		if headless && prompted.Load() {
			t.Error("a headless ask prompted the terminal")
		}
	}
}

// TestAskUserSeededAnswerSkipsEveryoneElse: a seeded answer is the first rung,
// and it resolves the row rather than only the call — so the next asker (an
// across: cell, a retried attempt) finds it recorded.
func TestAskUserSeededAnswerSkipsEveryoneElse(t *testing.T) {
	t.Parallel()

	fixture := newAskFixture(t)
	fixture.ctx = WithAnswerSeeds(fixture.ctx, []AnswerSeed{{Match: "minor bump", Answer: "minor"}})

	result := fixture.ask(impatient(""), "Is this a major or a minor bump?")

	if result["answer"] != "minor" || result["source"] != "seed" || result["answered"] != true {
		t.Errorf("seeded ask = %v, want answered/minor/seed", result)
	}

	pending, err := fixture.store.Questions(fixture.ctx, true, 0)
	if err != nil {
		t.Fatalf("Questions: %v", err)
	}

	if len(pending) != 0 {
		t.Errorf("a seeded question stayed pending: %+v", pending)
	}
}

// TestAskUserMemoAnswersTheSecondAsker is the across:/in_parallel:/attempts:
// case: the same question asked twice in one run reaches the recorded answer
// without anybody being asked again. The second call uses a grant that would
// give up instantly, so a memo miss shows up as a default rather than as a
// slow pass.
func TestAskUserMemoAnswersTheSecondAsker(t *testing.T) {
	t.Parallel()

	fixture := newAskFixture(t)
	fixture.ctx = WithAnswerSeeds(fixture.ctx, []AnswerSeed{{Match: "bump", Answer: "minor"}})

	fixture.ask(impatient(""), "Is this a major or a minor bump?")

	// A fresh grant with no seeds at all, standing in for another cell.
	fixture.ctx = WithAnswerSeeds(t.Context(), nil)
	fixture.ctx = events.WithRunID(fixture.ctx, "run-1")

	second := fixture.ask(impatient("patch"), "Is this a major or a minor bump?")

	if second["answer"] != "minor" || second["source"] != "memo" {
		t.Errorf("the second asker got %v, want the recorded minor from the memo", second)
	}

	if _, noted := second["note"]; noted {
		t.Errorf("an answered memo carried the nobody-answered note: %v", second)
	}
}

// TestAskUserMemoOfADefaultSaysNobodyAnswered: a memoized default is still a default, and the second asker is told so as the first was.
func TestAskUserMemoOfADefaultSaysNobodyAnswered(t *testing.T) {
	t.Parallel()

	fixture := newAskFixture(t)
	fixture.ask(impatient("patch"), "Which bump?")

	second := fixture.ask(askGrant{wait: time.Minute}, "Which bump?")

	if second["answer"] != "patch" || second["answered"] != false || second["source"] != "memo" {
		t.Errorf("memo of a default = %v, want the default, unanswered", second)
	}

	if note, _ := second["note"].(string); !strings.Contains(note, "nobody answered") {
		t.Errorf("memo of a default note = %q, want it to say nobody answered", note)
	}
}

// TestAnnounceQuestionListsTheOptions: the announcement is what a person at the terminal answers from, so a fenced question must show its options.
func TestAnnounceQuestionListsTheOptions(t *testing.T) {
	t.Parallel()

	ctx, out := captured()
	announceQuestion(ctx, store.Question{ID: 7, Question: "Which environment?", Options: []string{"staging", "prod"}}, time.Minute, "-p app")

	if offered := out.String(); !strings.Contains(offered, "question 7: options: staging | prod") {
		t.Errorf("announcement = %q, want the offered options listed", offered)
	}

	ctx, out = captured()
	announceQuestion(ctx, store.Question{ID: 8, Question: "Which environment?"}, time.Minute, "-p app")

	if open := out.String(); strings.Contains(open, "options:") {
		t.Errorf("announcement = %q, want no options line for a question that offered none", open)
	}
}

// TestAskUserExpiryUsesTheDeclaredDefaultAndSaysSo: the model is TOLD. An
// indistinguishable default is the runtime telling a model a person confirmed
// something no person saw.
func TestAskUserExpiryUsesTheDeclaredDefaultAndSaysSo(t *testing.T) {
	t.Parallel()

	fixture := newAskFixture(t)

	result := fixture.ask(impatient("patch"), "Which bump?")

	if result["answer"] != "patch" || result["source"] != "default" {
		t.Errorf("expired ask = %v, want the declared default", result)
	}

	if result["answered"] != false {
		t.Error("an expired question reported answered: true; nobody answered it")
	}

	if note, _ := result["note"].(string); !strings.Contains(note, "nobody answered") {
		t.Errorf("expired ask note = %q, want it to say nobody answered", note)
	}

	if fixture.env.ask.state.aborted() != nil {
		t.Error("a question with a declared default aborted the step")
	}
}

// TestAskUserExpiryWithoutADefaultAbortsTheStep: aborted, not failed — nobody
// decided anything. The latch is the only way a tool can say that, since a
// tool result is data by contract.
func TestAskUserExpiryWithoutADefaultAbortsTheStep(t *testing.T) {
	t.Parallel()

	fixture := newAskFixture(t)

	result := fixture.ask(impatient(""), "Which bump?")

	if _, isError := result["error"]; !isError {
		t.Errorf("an unanswerable expiry returned %v, want an error result", result)
	}

	abortErr := fixture.env.ask.state.aborted()
	if abortErr == nil {
		t.Fatal("an expiry with no default did not set the abort latch, so the step would carry on without the fact")
	}

	if !strings.Contains(abortErr.Error(), "expired unanswered") {
		t.Errorf("abort error = %q, want it to name the unanswered question", abortErr)
	}
}

// TestAskUserRecordsWhatWasOfferedBeforeAnybodyAnswers: the row is written
// first, so a step killed mid-wait still leaves behind what it wanted to know.
func TestAskUserRecordsWhatWasOfferedBeforeAnybodyAnswers(t *testing.T) {
	t.Parallel()

	fixture := newAskFixture(t)

	fixture.ask(impatient("patch"), "Which bump?", "major", "minor", "patch")

	questions, err := fixture.store.Questions(fixture.ctx, true, 0)
	if err != nil {
		t.Fatalf("Questions: %v", err)
	}

	if len(questions) != 0 {
		t.Fatalf("the expired question is still pending: %+v", questions)
	}

	recorded, err := fixture.store.QuestionStatus(fixture.ctx, 1)
	if err != nil {
		t.Fatalf("QuestionStatus: %v", err)
	}

	if len(recorded.Options) != 3 || recorded.AgentName != "writer" || recorded.JobName != "release-note" {
		t.Errorf("recorded question = %+v, want the offered options and the asking step's identity", recorded)
	}
}

// TestAskUserMasksWhatItRecords: the questions page reads the row, and no run's masking reaches it there.
func TestAskUserMasksWhatItRecords(t *testing.T) {
	t.Parallel()

	fixture := newAskFixture(t)

	secrets := &redact.Secrets{}
	secrets.Add("hunter2-token")
	fixture.ctx = redact.WithSecrets(fixture.ctx, secrets)

	fixture.ask(impatient("no"), "Use hunter2-token?", "yes, hunter2-token", "no")

	recorded, err := fixture.store.QuestionStatus(fixture.ctx, 1)
	if err != nil {
		t.Fatalf("QuestionStatus: %v", err)
	}

	if recorded.Question != "Use ***?" || recorded.Options[0] != "yes, ***" {
		t.Errorf("recorded %q with options %q, want the token masked in both", recorded.Question, recorded.Options)
	}
}

// TestAskUserTerminalAnswerWins covers the inline-human rung through its seam.
// The prompter stands in for somebody typing, which no test can have — but the
// rest of the path (record the row, report the answer, name the answerer) is
// the real one.
func TestAskUserTerminalAnswerWins(t *testing.T) {
	t.Parallel()

	fixture := newAskFixture(t)
	fixture.env.ask.prompt = func(context.Context, store.Question) (string, bool) {
		return "minor", true
	}

	result := fixture.ask(askGrant{wait: 5 * time.Second}, "Which bump?")

	if result["answer"] != "minor" || result["answered"] != true {
		t.Errorf("terminal ask = %v, want the typed answer", result)
	}

	recorded, err := fixture.store.QuestionStatus(fixture.ctx, 1)
	if err != nil {
		t.Fatalf("QuestionStatus: %v", err)
	}

	if recorded.Status != "answered" || recorded.Answer != "minor" {
		t.Errorf("recorded question = %+v, want the typed answer recorded", recorded)
	}
}

// TestAskUserAnswerFromAnotherProcessEndsTheWait: `steps answer` and the web
// UI write the row, and a parked call is polling it. The row is the answer of
// record; this process is only reading it.
func TestAskUserAnswerFromAnotherProcessEndsTheWait(t *testing.T) {
	t.Parallel()

	fixture := newAskFixture(t)

	go func() {
		for range 100 {
			err := fixture.store.AnswerQuestion(context.Background(), 1, "minor", "jtarchie")
			if err == nil {
				return
			}

			time.Sleep(10 * time.Millisecond)
		}
	}()

	result := fixture.ask(askGrant{wait: 10 * time.Second}, "Which bump?")

	if result["answer"] != "minor" || result["source"] != "jtarchie" {
		t.Errorf("parked ask = %v, want the out-of-band answer and who gave it", result)
	}
}

// questionsFacet names the embedded interface something other than Questions, which is also one of its methods.
type questionsFacet = store.Questions

// answeredAfterTheFirstPoll answers the moment the wait has read "pending" once, and keeps the time of every read from then on: the scripted case, `steps questions answer` straight after the question.
type answeredAfterTheFirstPoll struct {
	questionsFacet

	reads *[]time.Time
}

func (s answeredAfterTheFirstPoll) QuestionStatus(ctx context.Context, id int64) (store.Question, error) {
	question, err := s.questionsFacet.QuestionStatus(ctx, id)
	if err != nil || (len(*s.reads) == 0 && question.Status != store.QuestionPending) {
		return question, err //nolint:wrapcheck // a double answering what the store answers
	}

	*s.reads = append(*s.reads, time.Now())

	if len(*s.reads) == 1 {
		err = s.AnswerQuestion(ctx, id, "minor", "jtarchie")
	}

	return question, err //nolint:wrapcheck // a double answering what the store answers
}

// TestAskUserAnswerJustAfterTheParkIsSeenPromptly: at a fixed two-second poll an answer given just after the question sat recorded for two seconds. Asserted on the gap between the first two reads rather than on the whole wait, so a loaded machine has half the ceiling to schedule one short sleep in, and a fixed interval cannot meet it.
func TestAskUserAnswerJustAfterTheParkIsSeenPromptly(t *testing.T) {
	t.Parallel()

	fixture := newAskFixture(t)

	var reads []time.Time

	fixture.env.ask.st = answeredAfterTheFirstPoll{questionsFacet: fixture.store, reads: &reads}

	result := fixture.ask(askGrant{wait: 10 * time.Second}, "Which bump?")
	if result["answer"] != "minor" {
		t.Fatalf("parked ask = %v, want the out-of-band answer", result)
	}

	if len(reads) != 2 {
		t.Fatalf("the wait read the question %d times, want the pending read and the one that saw the answer", len(reads))
	}

	if gap := reads[1].Sub(reads[0]); gap > askUserPollInterval/2 {
		t.Errorf("the second read came %s after the first, want well inside the %s poll ceiling", gap, askUserPollInterval)
	}
}

// TestAskUserAnswerInsideTheRecordWindowIsNotAMemo: the store records a
// question and reads it back, and a person can answer between the two. That
// row is this call's own — nothing earlier in the run asked it — so the answer
// is the person's, not a memo hit. It read as "memo" once a wider read pool
// made the window long enough for the test above to land in it.
func TestAskUserAnswerInsideTheRecordWindowIsNotAMemo(t *testing.T) {
	t.Parallel()

	fixture := newAskFixture(t)
	fixture.env.ask.st = answeredOnRecord{questionStore: fixture.store, answer: "minor", by: "jtarchie"}

	result := fixture.ask(askGrant{wait: 5 * time.Second}, "Which bump?")

	if result["answer"] != "minor" || result["answered"] != true || result["source"] != "jtarchie" {
		t.Errorf("ask answered inside the record window = %v, want the answer attributed to who gave it", result)
	}
}

// answeredOnRecord is a store whose every question is answered by somebody
// else before AskQuestion returns, which is the window a real answer can land
// in.
type answeredOnRecord struct {
	questionStore
	answer, by string
}

func (a answeredOnRecord) AskQuestion(ctx context.Context, question store.Question) (store.Question, bool, error) {
	row, existing, err := a.questionStore.AskQuestion(ctx, question)
	if err != nil {
		return store.Question{}, false, fmt.Errorf("ask: %w", err)
	}

	if existing {
		return row, true, nil
	}

	err = a.AnswerQuestion(ctx, row.ID, a.answer, a.by)
	if err != nil {
		return store.Question{}, false, fmt.Errorf("answer: %w", err)
	}

	row, err = a.QuestionStatus(ctx, row.ID)
	if err != nil {
		return store.Question{}, false, fmt.Errorf("read back: %w", err)
	}

	return row, false, nil
}

// TestAskUserAbandonsItsQuestionWhenTheStepEnds: an unanswerable question left
// sitting pending forever in `steps questions` is the same class of lie as a
// default presented as a person's decision.
func TestAskUserAbandonsItsQuestionWhenTheStepEnds(t *testing.T) {
	t.Parallel()

	fixture := newAskFixture(t)

	ctx, cancel := context.WithCancel(fixture.ctx)
	fixture.ctx = ctx

	go func() {
		time.Sleep(50 * time.Millisecond)
		cancel()
	}()

	result := fixture.ask(askGrant{wait: time.Minute}, "Which bump?")

	if _, isError := result["error"]; !isError {
		t.Errorf("an abandoned question returned %v, want an error result", result)
	}

	pending, err := fixture.store.Questions(context.Background(), true, 0)
	if err != nil {
		t.Fatalf("Questions: %v", err)
	}

	if len(pending) != 0 {
		t.Errorf("the abandoned question is still listed as answerable: %+v", pending)
	}
}

// questionStore renames the facet so embedding it does not shadow its own
// Questions method with the field of the same name.
type questionStore = store.Questions

// cancelOnStatus is a question store whose status read is where the step
// ends: it cancels the step's context and fails the read the way a query
// interrupted by that cancel does.
type cancelOnStatus struct {
	questionStore

	cancel context.CancelFunc
}

func (c cancelOnStatus) QuestionStatus(_ context.Context, _ int64) (store.Question, error) {
	c.cancel()

	return store.Question{}, context.Canceled
}

// TestAskUserAbandonsItsQuestionWhenTheStepEndsMidRead: the cancel can land
// inside the poll's own status read rather than in the select after it, and
// that read's error must not skip the close — it did, and left the row
// pending forever under load.
func TestAskUserAbandonsItsQuestionWhenTheStepEndsMidRead(t *testing.T) {
	t.Parallel()

	fixture := newAskFixture(t)

	ctx, cancel := context.WithCancel(fixture.ctx)
	fixture.ctx = ctx
	fixture.env.ask.st = cancelOnStatus{questionStore: fixture.store, cancel: cancel}

	result := fixture.ask(askGrant{wait: time.Minute}, "Which bump?")

	if _, isError := result["error"]; !isError {
		t.Errorf("an abandoned question returned %v, want an error result", result)
	}

	pending, err := fixture.store.Questions(context.Background(), true, 0)
	if err != nil {
		t.Fatalf("Questions: %v", err)
	}

	if len(pending) != 0 {
		t.Errorf("the abandoned question is still listed as answerable: %+v", pending)
	}
}

// cancelOnAnswer is a question store whose answer write is where the step
// ends, the same shape as cancelOnStatus one rung earlier.
type cancelOnAnswer struct {
	questionStore

	cancel context.CancelFunc
}

func (c cancelOnAnswer) AnswerQuestion(_ context.Context, _ int64, _, _ string) error {
	c.cancel()

	return context.Canceled
}

// TestAskUserAbandonsItsQuestionWhenTheStepEndsMidAnswer: a seeded answer
// whose write is cut off by the step ending must close the row, not leave it
// pending with nobody left to answer it.
func TestAskUserAbandonsItsQuestionWhenTheStepEndsMidAnswer(t *testing.T) {
	t.Parallel()

	fixture := newAskFixture(t)

	ctx, cancel := context.WithCancel(WithAnswerSeeds(fixture.ctx, []AnswerSeed{{Match: "bump", Answer: "minor"}}))
	fixture.ctx = ctx
	fixture.env.ask.st = cancelOnAnswer{questionStore: fixture.store, cancel: cancel}

	result := fixture.ask(askGrant{wait: time.Minute}, "Which bump?")

	if _, isError := result["error"]; !isError {
		t.Errorf("an abandoned question returned %v, want an error result", result)
	}

	pending, err := fixture.store.Questions(context.Background(), true, 0)
	if err != nil {
		t.Fatalf("Questions: %v", err)
	}

	if len(pending) != 0 {
		t.Errorf("the abandoned question is still listed as answerable: %+v", pending)
	}
}

// cancelAfterInsert is a question store whose ask is where the step ends: the INSERT commits, then the cancel cuts off the read-back, the way sqlite's two-statement AskQuestion loses it.
type cancelAfterInsert struct {
	questionStore

	cancel context.CancelFunc
}

func (c cancelAfterInsert) AskQuestion(ctx context.Context, question store.Question) (store.Question, bool, error) {
	row, existing, err := c.questionStore.AskQuestion(context.WithoutCancel(ctx), question)
	c.cancel()

	if err != nil {
		return store.Question{}, false, fmt.Errorf("ask: %w", err)
	}

	if ctx.Err() != nil {
		return store.Question{}, false, context.Canceled
	}

	return row, existing, nil
}

// TestAskUserAbandonsItsQuestionWhenTheStepEndsMidAsk: a cancel between the insert and its read-back left a committed row nobody held the id of, pending forever; it flaked the plain abandon test under load.
func TestAskUserAbandonsItsQuestionWhenTheStepEndsMidAsk(t *testing.T) {
	t.Parallel()

	fixture := newAskFixture(t)

	ctx, cancel := context.WithCancel(fixture.ctx)
	fixture.ctx = ctx
	fixture.env.ask.st = cancelAfterInsert{questionStore: fixture.store, cancel: cancel}

	result := fixture.ask(askGrant{wait: time.Minute}, "Which bump?")

	if _, isError := result["error"]; !isError {
		t.Errorf("an abandoned question returned %v, want an error result", result)
	}

	pending, err := fixture.store.Questions(context.Background(), true, 0)
	if err != nil {
		t.Fatalf("Questions: %v", err)
	}

	if len(pending) != 0 {
		t.Errorf("the abandoned question is still listed as answerable: %+v", pending)
	}
}

// TestAskUserWithoutARunSaysSo: a hook conversation holds no store, and a
// question nothing could ever surface must be reported as data rather than
// parked against a row that does not exist.
func TestAskUserWithoutARunSaysSo(t *testing.T) {
	t.Parallel()

	grant := askGrant{wait: time.Second}

	result := grant.ask(t.Context(), map[string]any{askUserQuestionArg: "Which bump?"}, toolEnv{})

	message, _ := result["error"].(string)
	if !strings.Contains(message, "nobody to ask") {
		t.Errorf("ask without a run = %v, want an explanation the model can act on", result)
	}
}

// TestAskUserRefusesAnEmptyQuestion: the model gets told what is missing, on
// its own next turn, like every other bad-argument case.
func TestAskUserRefusesAnEmptyQuestion(t *testing.T) {
	t.Parallel()

	fixture := newAskFixture(t)

	result := fixture.ask(askGrant{wait: time.Second}, "   ")

	if message, _ := result["error"].(string); !strings.Contains(message, "question is required") {
		t.Errorf("empty question = %v, want a recoverable argument error", result)
	}
}

// TestApplyQuestionBudgetBindsMaxQuestions proves max_questions: reaches the
// machinery that enforces it — the max_calls: counter, which is what makes the
// (N+1)th ask ordinary tool-result data rather than an aborted attempt.
func TestApplyQuestionBudgetBindsMaxQuestions(t *testing.T) {
	t.Parallel()

	tools := agentTools{
		registry: map[string]toolImpl{config.AskUserBuiltinName: nil},
		maxCalls: map[string]int{},
	}

	applyQuestionBudget(tools, config.ResolvedInvocation{MaxQuestions: 3})

	if tools.maxCalls[config.AskUserBuiltinName] != 3 {
		t.Errorf("max_questions bound %d calls, want 3", tools.maxCalls[config.AskUserBuiltinName])
	}

	// 0 is no cap, per the convention every other dial follows.
	uncapped := agentTools{
		registry: map[string]toolImpl{config.AskUserBuiltinName: nil},
		maxCalls: map[string]int{},
	}

	applyQuestionBudget(uncapped, config.ResolvedInvocation{MaxQuestions: 0})

	if _, capped := uncapped.maxCalls[config.AskUserBuiltinName]; capped {
		t.Error("max_questions: 0 bound a budget; 0 means no cap")
	}

	// And a step that cannot ask gets no budget, which is what keeps the dial
	// out of the merkle content of every agent step that never asks anything.
	ungranted := agentTools{registry: map[string]toolImpl{}, maxCalls: map[string]int{}}

	applyQuestionBudget(ungranted, config.ResolvedInvocation{MaxQuestions: 3})

	if len(ungranted.maxCalls) != 0 {
		t.Errorf("a step without an ask_user grant got a question budget: %v", ungranted.maxCalls)
	}
}

// TestParseAnswerSeed: the match may not contain an =, the answer may.
func TestParseAnswerSeed(t *testing.T) {
	t.Parallel()

	seed, err := ParseAnswerSeed("which bump=key=value")
	if err != nil {
		t.Fatalf("ParseAnswerSeed: %v", err)
	}

	if seed.Match != "which bump" || seed.Answer != "key=value" {
		t.Errorf("ParseAnswerSeed = %+v, want the first = to split it", seed)
	}

	for _, bad := range []string{"no separator", "=answer", "match="} {
		_, err := ParseAnswerSeed(bad)
		if err == nil {
			t.Errorf("ParseAnswerSeed(%q) was accepted", bad)
		}
	}
}

// TestAskUserResponderAnswersBeforeAnybodyIsAsked is the escalation rung: a
// bigger model answers, the row says an agent did, and no person is disturbed.
func TestAskUserResponderAnswersBeforeAnybodyIsAsked(t *testing.T) {
	t.Parallel()

	fixture := newAskFixture(t)
	fixture.env.dir = t.TempDir()

	fake := &fakeLLM{responses: []*model.LLMResponse{
		{Content: &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{{Text: "  minor  "}}}},
	}}
	responder := newTestSubAgent(t, fake)

	grant := impatient("patch")
	grant.answeredBy, grant.responder = "architect", responder.run

	result := fixture.ask(grant, "Which bump?", "major", "minor", "patch")

	if result["answer"] != "minor" || result["answered"] != true {
		t.Errorf("responder ask = %v, want the responder's answer", result)
	}

	if len(fake.requests) == 0 {
		t.Fatal("the responder was never asked")
	}

	var asked strings.Builder

	for _, content := range fake.requests[0].Contents {
		for _, part := range content.Parts {
			asked.WriteString(part.Text)
		}
	}

	if !strings.Contains(asked.String(), "The answers it expects: major, minor, patch") {
		t.Errorf("the responder was not told the offered options:\n%s", asked.String())
	}

	// Which channel answered is the thing worth recording: an escalation a
	// person could have intercepted reads differently in an audit than a
	// person's own decision.
	recorded, err := fixture.store.QuestionStatus(fixture.ctx, 1)
	if err != nil {
		t.Fatalf("QuestionStatus: %v", err)
	}

	if recorded.AnsweredBy != "agent:architect" {
		t.Errorf("recorded answered_by = %q, want it to name the responding agent", recorded.AnsweredBy)
	}
}

// TestAskUserResponderFailureFallsThroughToAPerson: the ladder is a ladder. A
// responder that errors, or that answers with nothing, must not resolve the
// question — it hands it on, which here means the declared default.
func TestAskUserResponderFailureFallsThroughToAPerson(t *testing.T) {
	t.Parallel()

	for name, fake := range map[string]*fakeLLM{
		"responder errored": {errs: []error{errors.New("boom")}},
		"responder said nothing": {responses: []*model.LLMResponse{
			{Content: &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{{Text: "   "}}}},
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			fixture := newAskFixture(t)
			fixture.env.dir = t.TempDir()

			responder := newTestSubAgent(t, fake)

			grant := impatient("patch")
			grant.answeredBy, grant.responder = "architect", responder.run

			result := fixture.ask(grant, "Which bump?")

			if result["answer"] != "patch" || result["source"] != "default" {
				t.Errorf("ask after a failed responder = %v, want the fall-through default", result)
			}
		})
	}
}

// TestBuildAskUserToolRefusesAWaitItCannotHonour: the deadline on this grant
// is how long a person is waited on, so a value that would silently not bind
// is refused at preparation rather than discovered by somebody waiting.
func TestBuildAskUserToolRefusesAWaitItCannotHonour(t *testing.T) {
	t.Parallel()

	for _, timeout := range []string{"soon", "0", "-5m"} {
		_, _, _, err := buildAskUserTool(t.Context(), nil, config.ToolSpec{
			Builtin: config.AskUserBuiltinName, Timeout: timeout,
		})
		if err == nil {
			t.Errorf("timeout %q was accepted as a wait", timeout)
		}
	}
}

// TestBuildAskUserToolBindsTheGrantsWait: the declaration reaches the model
// under the tool's own name, and the wait the pipeline declared is the one the
// impl uses — not the package default.
func TestBuildAskUserToolBindsTheGrantsWait(t *testing.T) {
	t.Parallel()

	decl, impl, closer, err := buildAskUserTool(t.Context(), nil, config.ToolSpec{
		Builtin: config.AskUserBuiltinName, Timeout: "90s", Default: "patch",
	})
	if err != nil {
		t.Fatalf("buildAskUserTool: %v", err)
	}

	if closer != nil {
		t.Error("a grant with no responder opened something that needs closing")
	}

	if decl.Name != config.AskUserBuiltinName || impl == nil {
		t.Fatalf("declaration = %+v, impl == nil: %v", decl, impl == nil)
	}

	if _, required := decl.Parameters.Properties[askUserQuestionArg]; !required {
		t.Errorf("the declaration offers no %q argument: %+v", askUserQuestionArg, decl.Parameters)
	}

	// A responder needs a config to resolve against; without one the grant
	// cannot be honoured and must not be silently downgraded to "park it".
	_, _, _, err = buildAskUserTool(t.Context(), nil, config.ToolSpec{
		Builtin: config.AskUserBuiltinName, AnsweredBy: "architect",
	})
	if err == nil {
		t.Error("answered_by was accepted with no config to resolve the responder")
	}
}

// TestBuildAskUserToolResolvesItsResponder crosses build→ask: answered_by: resolved against a real config answers the question and is named on the row.
func TestBuildAskUserToolResolvesItsResponder(t *testing.T) {
	t.Parallel()

	endpoint, _ := togglableProbeEndpoint(t)
	cfg := &config.Config{Agents: []config.Agent{{
		Name: "resolved-architect", Source: config.AgentSource{Model: "architect-model", Endpoint: endpoint},
	}}}

	_, impl, closer, err := buildAskUserTool(t.Context(), cfg, config.ToolSpec{
		Builtin: config.AskUserBuiltinName, AnsweredBy: "resolved-architect", Timeout: "1s",
	})
	if err != nil {
		t.Fatalf("buildAskUserTool: %v", err)
	}

	if closer != nil {
		t.Cleanup(func() { _ = closer.Close() })
	}

	fixture := newAskFixture(t)
	fixture.env.dir = t.TempDir()

	result := impl(fixture.ctx, map[string]any{askUserQuestionArg: "Which bump?"}, fixture.env)
	if result["answer"] != "hi" || result["source"] != "agent:resolved-architect" {
		t.Errorf("ask = %v, want the resolved responder's answer", result)
	}
}

// TestAskUserWaitReadsTheGrant is what the CLI path uses to size the child's
// own tool-call deadline, and it has to agree with what the impl waits.
func TestAskUserWaitReadsTheGrant(t *testing.T) {
	t.Parallel()

	specs := []config.ToolSpec{{Builtin: "read_file"}, {Builtin: config.AskUserBuiltinName, Timeout: "12m"}}
	if got := askUserWait(specs); got != 12*time.Minute {
		t.Errorf("askUserWait = %s, want 12m", got)
	}

	if got := askUserWait([]config.ToolSpec{{Builtin: config.AskUserBuiltinName}}); got != defaultAskUserWait {
		t.Errorf("askUserWait with no timeout = %s, want the package default", got)
	}
}

// TestAskUserMemoDoesNotReplayAnUnansweredQuestion: the memo returns an
// ANSWER, and an expired-with-no-default row has none. Handing that back as a
// resolved call gave the second asker an empty string labelled as a default
// the pipeline never declared — this design's own audit lie, with nothing in
// it — and left the step running.
func TestAskUserMemoDoesNotReplayAnUnansweredQuestion(t *testing.T) {
	t.Parallel()

	fixture := newAskFixture(t)

	// The first asker gives up with nothing: no default, so it aborts.
	fixture.ask(impatient(""), "Which bump?")

	// A second cell of the same matrix reaches the same row.
	fresh := newAskFixture(t)
	fresh.store, fresh.ctx = fixture.store, fixture.ctx
	fresh.env.ask = fixture.env.ask
	fresh.env.ask.state = &askState{}

	second := fresh.ask(askGrant{wait: time.Minute}, "Which bump?")

	if _, isError := second["error"]; !isError {
		t.Errorf("the second asker got %v, want the first one's ending repeated", second)
	}

	if answer, given := second["answer"]; given && answer != "" {
		t.Errorf("the memo produced an answer nobody gave: %v", answer)
	}

	if fresh.env.ask.state.aborted() == nil {
		t.Error("the second asker carried on from a question that was never answered")
	}
}

// TestAskUserExpiryYieldsToAnAnswerThatJustLanded: the poll sleeps in whole
// intervals, so "the deadline passed" and "nobody answered" are different
// statements. A person who typed at T-0.1s lands while the loop is asleep, and
// expiring on the clock alone would discard the answer the row already holds
// and abort a step somebody just unparked.
func TestAskUserExpiryYieldsToAnAnswerThatJustLanded(t *testing.T) {
	t.Parallel()

	fixture := newAskFixture(t)

	row, _, err := fixture.store.AskQuestion(fixture.ctx, store.Question{
		RunID: "run-1", JobName: "release-note", AgentName: "writer", Question: "Which bump?",
	})
	if err != nil {
		t.Fatalf("AskQuestion: %v", err)
	}

	// Recorded before the expiry runs — the state a slept-through poll wakes to.
	err = fixture.store.AnswerQuestion(fixture.ctx, row.ID, "minor", "jtarchie")
	if err != nil {
		t.Fatalf("AnswerQuestion: %v", err)
	}

	result := impatient("").expire(fixture.ctx, fixture.env, row)

	if result["answer"] != "minor" || result["source"] != "jtarchie" {
		t.Errorf("expire() = %v, want the answer that landed before the deadline", result)
	}

	if fixture.env.ask.state.aborted() != nil {
		t.Error("a question somebody answered aborted the step anyway")
	}
}

// TestAskUserExpiryTakesAnAnswerAlreadyTyped: the terminal answer lands in a
// buffered channel the loop reads only after its poll, so a poll that finds
// the deadline passed must take a typed answer waiting there rather than
// expire over it.
func TestAskUserExpiryTakesAnAnswerAlreadyTyped(t *testing.T) {
	t.Parallel()

	fixture := newAskFixture(t)

	row, _, err := fixture.store.AskQuestion(fixture.ctx, store.Question{
		RunID: "run-1", JobName: "release-note", AgentName: "writer", Question: "Which bump?",
	})
	if err != nil {
		t.Fatalf("AskQuestion: %v", err)
	}

	typed := make(chan string, 1)
	typed <- "minor"

	result := impatient("").poll(fixture.ctx, fixture.env, row, time.Now().Add(-time.Second), typed)

	if result["answer"] != "minor" || result["source"] != "terminal" {
		t.Errorf("poll() = %v, want the answer typed before the deadline", result)
	}

	if fixture.env.ask.state.aborted() != nil {
		t.Error("a question answered at the terminal aborted the step anyway")
	}
}

// TestAskUserRefusesOptionsRequiredWithNothingOffered: a fence that admits
// nothing is a deadlock, not a fence — every channel would refuse every
// possible answer and the question would run its whole wait out with no
// diagnostic naming the cause.
func TestAskUserRefusesOptionsRequiredWithNothingOffered(t *testing.T) {
	t.Parallel()

	fixture := newAskFixture(t)

	grant := impatient("patch")
	grant.optionsRequired = true

	result := fixture.ask(grant, "Which environment?")

	message, _ := result["error"].(string)
	if !strings.Contains(message, "options list") {
		t.Errorf("ask = %v, want a refusal the model can fix by asking again with options", result)
	}

	pending, err := fixture.store.Questions(fixture.ctx, true, 0)
	if err != nil {
		t.Fatalf("Questions: %v", err)
	}

	if len(pending) != 0 {
		t.Errorf("an unanswerable question was parked for a person anyway: %+v", pending)
	}
}

// TestAskUserKeepsWaitingAfterARefusedTerminalAnswer: an answer the options
// fence rejects leaves the question OPEN. Returning an error there ended the
// wait and stranded the row pending, with the person still sitting at the
// terminal and `steps answer` still able to land.
func TestAskUserKeepsWaitingAfterARefusedTerminalAnswer(t *testing.T) {
	t.Parallel()

	fixture := newAskFixture(t)

	typed := make(chan string, 2)
	typed <- "canary" // not on the list
	typed <- "prod"   // the correction

	fixture.env.ask.prompt = func(ctx context.Context, _ store.Question) (string, bool) {
		select {
		case answer := <-typed:
			return answer, true
		case <-ctx.Done():
			return "", false
		}
	}

	grant := askGrant{wait: 10 * time.Second, optionsRequired: true}

	result := fixture.ask(grant, "Which environment?", "staging", "prod")

	if result["answer"] != "prod" || result["answered"] != true {
		t.Errorf("ask = %v, want the corrected answer after the refused one", result)
	}
}

// TestSubAgentCarriesTheAskContext: a sub-agent granted ask_user asks on
// behalf of the same recorded run. Building its env without the parent's ask
// context told it there was nobody to ask on a run that manifestly had
// somebody — and nothing at load rejected the grant, so the capability
// silently did not exist one level down.
func TestSubAgentCarriesTheAskContext(t *testing.T) {
	t.Parallel()

	parent := newAskFixture(t)
	child := parent.env.ask.forAgent("helper")

	if child.st != parent.env.ask.st || child.jobName != parent.env.ask.jobName {
		t.Error("a sub-agent's ask context lost the run it belongs to")
	}

	if child.agentName != "helper" {
		t.Errorf("a sub-agent's question would be filed under %q, want the child's own name", child.agentName)
	}

	// And it really reaches the tool: asking through the child's context
	// records a row naming the child.
	env := parent.env
	env.ask = child

	grant := impatient("patch")
	grant.ask(parent.ctx, map[string]any{askUserQuestionArg: "Which bump?"}, env)

	recorded, err := parent.store.QuestionStatus(parent.ctx, 1)
	if err != nil {
		t.Fatalf("QuestionStatus: %v", err)
	}

	if recorded.AgentName != "helper" {
		t.Errorf("recorded agent = %q, want the sub-agent that asked", recorded.AgentName)
	}
}

// A daemon sets no WithAnswerDB and its hint must still name the pipeline; only a local run's names a file.
func TestAnswerFlagsNameTheDatabaseOnlyWhenTold(t *testing.T) {
	t.Parallel()

	got := AnswerFlags(t.Context(), "app")
	if got != "-p app" {
		t.Errorf("with no database recorded, AnswerFlags = %q, want %q", got, "-p app")
	}

	got = AnswerFlags(WithAnswerDB(t.Context(), ".steps/app.yml.db"), "app")
	if got != "-p app --db .steps/app.yml.db" {
		t.Errorf("with a local run's database, AnswerFlags = %q, want it named", got)
	}
}

// TestAskUserReadsOptionsAsTheModelSendsThem: through JSON the options arrive as []any, and a blank entry is a choice nobody can type — recorded, it would also let options_required pass a question that offered nothing real.
func TestAskUserReadsOptionsAsTheModelSendsThem(t *testing.T) {
	t.Parallel()

	fixture := newAskFixture(t)

	impatient("staging").ask(fixture.ctx, map[string]any{
		askUserQuestionArg: "Which environment?",
		askUserOptionsArg:  []any{"staging", "", 7, "prod"},
	}, fixture.env)

	recorded, err := fixture.store.QuestionStatus(fixture.ctx, 1)
	if err != nil {
		t.Fatalf("QuestionStatus: %v", err)
	}

	if strings.Join(recorded.Options, "|") != "staging|prod" {
		t.Errorf("recorded options = %q, want only the two real choices", recorded.Options)
	}
}
