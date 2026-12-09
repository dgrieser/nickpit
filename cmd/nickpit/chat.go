package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/dgrieser/nickpit/internal/config"
	"github.com/dgrieser/nickpit/internal/git"
	"github.com/dgrieser/nickpit/internal/llm"
	"github.com/dgrieser/nickpit/internal/logging"
	"github.com/dgrieser/nickpit/internal/model"
	"github.com/dgrieser/nickpit/internal/projectcontext"
	"github.com/dgrieser/nickpit/internal/retrieval"
	"github.com/dgrieser/nickpit/internal/review"
	"github.com/dgrieser/nickpit/internal/scm/forges"
	glscm "github.com/dgrieser/nickpit/internal/scm/gitlab"
	"github.com/dgrieser/nickpit/internal/scm/reviewmd"
	"github.com/dgrieser/nickpit/internal/serve"
	"github.com/dgrieser/nickpit/internal/session"
	"github.com/dgrieser/nickpit/internal/styleguide"
	"github.com/mittwald/cli-kit/cobrax"
	"github.com/mittwald/cli-kit/term"
	"github.com/spf13/cobra"
)

type chatOptions struct {
	updateStateDir      string
	updateJobID         string
	sessionID           string
	findingID           string
	fromJSON            string
	gitlab              bool
	rawURL              string
	repo                string
	mrID                int
	selectMR            bool
	reviewID            string
	repoRoot            string
	replyDiscussion     string
	replyNote           int
	replyRequested      bool
	replyMuteEmoji      string
	replyCommandKeyword string
	replySkipPhrases    []string
	// withComments asks for the request's own discussion in the review context,
	// whatever the review ran with: a chat started from a published review is
	// about what has been said on the request as much as about the findings.
	withComments bool
	// anyMarkerAuthor reassembles the review from markers whoever wrote them,
	// for a chat opened on a review this token did not publish (another group's
	// bot, a colleague's run). Markers are forgeable, so this is only ever set
	// by a caller that already listed the review that way.
	anyMarkerAuthor bool
}

type chatUpdateExecution struct {
	job   *serve.UpdateJob
	store *serve.UpdateStore
}

// errChatReplySuppressed crosses the chat command boundary as
// serve.ChatNoPostExitCode. It is distinct from both success (a reply was
// posted or became superseded) and failure (the daemon should retry).
var errChatReplySuppressed = errors.New("chat: reply suppressed by current response policy")

func (a *app) newChatCmd() *cobra.Command {
	var opts chatOptions
	cmd := &cobra.Command{
		Use:   "chat [question]",
		Short: "Discuss a review or a single finding with an agent",
		Long: "Start or resume a conversation about a completed review. With no " +
			"question argument and an interactive terminal, chat runs a REPL; with a " +
			"question it answers once and exits. Sessions are cached so they can be " +
			"resumed with --session. Evidence-backed corrections run in the background; " +
			"one-shot chat and /exit wait for pending updates. GitLab sessions also " +
			"update the published review, while the conversation stays local.",
		RunE: func(cmd *cobra.Command, args []string) error {
			return a.runChat(cmd.Context(), opts, args)
		},
		ValidArgsFunction: func(_ *cobra.Command, _ []string, _ string) ([]string, cobra.ShellCompDirective) {
			return nil, cobra.ShellCompDirectiveNoFileComp
		},
	}
	cmd.Flags().StringVar(&opts.sessionID, "session", "", "Resume an existing session by id")
	cmd.Flags().StringVar(&opts.updateStateDir, "update-state-dir", "", "Internal serve setting: durable update job directory")
	cmd.Flags().StringVar(&opts.updateJobID, "run-update-job", "", "Internal serve setting: execute a durable update job")
	_ = cmd.Flags().MarkHidden("update-state-dir")
	_ = cmd.Flags().MarkHidden("run-update-job")
	cmd.Flags().StringVar(&opts.findingID, "finding", "", "Focus the conversation on a specific finding id")
	cmd.Flags().StringVar(&opts.fromJSON, "from-json", "", "Start a session from a saved review JSON file")
	cmd.Flags().BoolVar(&opts.gitlab, "gitlab", false, "Start a session from a GitLab merge request (use with --url or --repo/--id)")
	cmd.Flags().StringVar(&opts.rawURL, "url", "", "GitLab merge request URL (with --gitlab)")
	cmd.Flags().StringVar(&opts.repo, "repo", "", "GitLab project group/name (with --gitlab)")
	cmd.Flags().IntVar(&opts.mrID, "id", 0, "GitLab merge request IID (with --gitlab; omit in a terminal to pick an open MR from a list)")
	addSelectFlag(cmd, &opts.selectMR, "an open merge request (with --gitlab)", requestSelectNote)
	cmd.Flags().StringVar(&opts.reviewID, "review-id", "", "Select a specific review when the MR carries more than one")
	cmd.Flags().StringVar(&opts.repoRoot, "repo-root", "", "Local checkout root the retrieval tools read from, overriding the automatic temporary checkout for remote sessions (defaults to the current directory for local sessions)")
	cmd.Flags().StringVar(&opts.replyDiscussion, "reply-discussion", "", "GitLab discussion id to answer in-thread: read the thread, run one discussion turn, and post the reply back to the MR (implies --gitlab; non-interactive)")
	cmd.Flags().IntVar(&opts.replyNote, "reply-note", 0, "With --reply-discussion, the triggering note id; the reply is skipped unless this note is still the latest, so racing or redelivered replies do not double-answer")
	cmd.Flags().BoolVar(&opts.replyRequested, "reply-requested", false, "Internal serve setting: triggering note was explicitly requested")
	cmd.Flags().StringVar(&opts.replyMuteEmoji, "reply-mute-emoji", "", "Internal serve setting: reaction that mutes discussion replies")
	cmd.Flags().StringVar(&opts.replyCommandKeyword, "reply-command-keyword", "nickpit", "Internal serve setting: response-control command keyword")
	cmd.Flags().StringArrayVar(&opts.replySkipPhrases, "reply-skip-phrase", nil, "Internal serve setting: full-line response skip phrase")
	_ = cmd.Flags().MarkHidden("reply-mute-emoji")
	_ = cmd.Flags().MarkHidden("reply-requested")
	_ = cmd.Flags().MarkHidden("reply-command-keyword")
	_ = cmd.Flags().MarkHidden("reply-skip-phrase")
	_ = cmd.MarkFlagFilename("from-json", "json")
	_ = cmd.MarkFlagDirname("repo-root")
	_ = cmd.RegisterFlagCompletionFunc("session", func(_ *cobra.Command, _ []string, prefix string) ([]string, cobra.ShellCompDirective) {
		return a.completeSessionIDs(prefix)
	})
	_ = cmd.RegisterFlagCompletionFunc("finding", func(_ *cobra.Command, _ []string, prefix string) ([]string, cobra.ShellCompDirective) {
		return a.completeChatFindingIDs(opts, prefix)
	})
	return cmd
}

func (a *app) completeChatFindingIDs(opts chatOptions, prefix string) ([]string, cobra.ShellCompDirective) {
	var result *model.ReviewResult
	switch {
	case opts.fromJSON != "":
		path := opts.fromJSON
		if !filepath.IsAbs(path) {
			path = filepath.Join(a.completionBaseDir(), path)
		}
		data, err := os.ReadFile(path) //nolint:gosec // G304: the path is the user's own CLI argument or configuration
		if err != nil {
			return nil, cobra.ShellCompDirectiveNoFileComp
		}
		var loaded model.ReviewResult
		if json.Unmarshal(data, &loaded) != nil {
			return nil, cobra.ShellCompDirectiveNoFileComp
		}
		result = &loaded
	case opts.gitlab || opts.replyDiscussion != "":
		return nil, cobra.ShellCompDirectiveNoFileComp
	default:
		store, err := session.NewStore(a.sessionDir)
		if err != nil {
			return nil, cobra.ShellCompDirectiveNoFileComp
		}
		var sess *session.Session
		if opts.sessionID != "" {
			sess, err = store.Load(opts.sessionID)
		} else {
			sess, err = store.Latest()
		}
		if err != nil || sess == nil {
			return nil, cobra.ShellCompDirectiveNoFileComp
		}
		result = sess.Result
	}
	if result == nil {
		return nil, cobra.ShellCompDirectiveNoFileComp
	}
	candidates := make([]string, 0, len(result.Findings))
	for _, finding := range result.Findings {
		// The title is model output: PlainLine keeps it to one line without
		// escape sequences, so it cannot cost the finding its candidate in
		// CompletePrefix's safety filter.
		title, _, _, _ := reviewmd.FindingDisplay(finding)
		if title = term.PlainLine(title); title == "" {
			candidates = append(candidates, finding.ID)
		} else {
			candidates = append(candidates, finding.ID+"\t"+title)
		}
	}
	return cobrax.CompletePrefix(candidates, prefix)
}

func (a *app) runChat(ctx context.Context, opts chatOptions, args []string) error {
	if err := validateChatSourceFlags(opts); err != nil {
		return err
	}
	// A relative --repo-root is resolved against THIS invocation's working
	// directory before it is used or persisted. A session resumed from another
	// directory would otherwise re-resolve the stored relative path there —
	// chatToolset only checks that the directory exists, so the retrieval
	// tools could end up inspecting an unrelated checkout or local files.
	if opts.repoRoot != "" {
		abs, err := filepath.Abs(opts.repoRoot)
		if err != nil {
			return fmt.Errorf("chat: resolving --repo-root: %w", err)
		}
		opts.repoRoot = abs
	}
	profileName, profile, err := a.loadProfileForSpec()
	if err != nil {
		return err
	}
	// Non-interactive GitLab thread-reply mode: read a discussion, answer it, and
	// post the reply back into the thread. This is what the serve daemon spawns,
	// and it is directly runnable from the terminal too.
	if opts.replyDiscussion != "" {
		if opts.updateJobID != "" {
			return a.runUpdateJob(ctx, profile, opts)
		}
		return a.runChatGitLabReply(ctx, profile, opts, nil)
	}
	// The store is opened only when this invocation loads from it or will
	// persist turns. An explicitly ephemeral chat from an external source
	// (--no-session with --from-json or --gitlab) needs neither — and must not
	// fail in minimal environments (no HOME/XDG_CACHE_HOME) where no cache
	// directory resolves.
	var store *session.Store
	if chatNeedsStore(opts, a.noSession) {
		var err error
		store, err = session.NewStore(a.sessionDir, session.WithMaxStored(profile.MaxSessions))
		if err != nil {
			return err
		}
	}
	logger := a.newLogger()
	// a.logf routes through a.logger; without this assignment every save-failure
	// warning in this command would be silently dropped.
	a.logger = logger
	logger.LogVersion(ctx)

	sess, created, err := a.resolveChatSession(ctx, store, profile, opts)
	if err != nil {
		return err
	}
	if sess.Result == nil {
		return fmt.Errorf("chat: session has no review to discuss")
	}
	// A session records the profile its review ran with; resume under that
	// profile (model, key, tokens, filters, styleguides) so the chat matches the
	// review being discussed — unless the user explicitly passed --profile. A
	// stored profile that no longer exists falls back to the active one with a
	// warning rather than stranding the session.
	if !created && !a.profileSet && sess.Profile != "" && sess.Profile != profileName {
		if storedName, stored, err := a.loadProfileNamed(sess.Profile); err != nil {
			a.logf(ctx, "chat: stored profile %q unavailable, using %q: %v", sess.Profile, profileName, err)
		} else {
			profileName, profile = storedName, stored
		}
	}
	// The session records the model the review actually ran with (including any
	// --model override at review time, or a profile model that has since
	// changed). Reproduce it unless the user explicitly overrides --model for
	// this chat.
	if a.model == "" && sess.Model != "" {
		profile = profile.WithModel(sess.Model)
	}
	// The result also records the LLM endpoint the review ran against (a
	// one-off --base-url, or a profile endpoint that has since changed). API
	// keys are never persisted, so a diverging endpoint cannot be restored
	// safely: pairing the ACTIVE profile's key with the SAVED endpoint would
	// disclose the key to another provider, while silently keeping the active
	// endpoint would route the review's code context (and a possibly
	// provider-specific model) elsewhere. Fail with the choice spelled out
	// instead of silently picking either side; an explicit --base-url is an
	// informed override and wins, paired with the active profile's key.
	// (GitLab-reassembled sessions have no saved endpoint: it is deliberately
	// never carried in MR markers.)
	if a.baseURL == "" && sess.Result.BaseURL != "" && !sameLLMEndpoint(sess.Result.BaseURL, profile.BaseURL) {
		return fmt.Errorf("chat: session %s was reviewed against LLM endpoint %q, but the active profile targets %q with its own API key; select the review's profile, or pass --base-url (with matching credentials in the environment) to choose the endpoint explicitly",
			sess.ID, sess.Result.BaseURL, profile.BaseURL)
	}
	if opts.findingID != "" {
		sess.PinnedFindingID = opts.findingID
	}
	// A pinned id that does not exist in the review (a typo, or an id from
	// another review) would start a paid model turn with a contradictory
	// focus_finding_id and no opener; fail clearly before the first turn. This
	// also catches a stale pin persisted in a resumed session.
	if sess.PinnedFindingID != "" && !findingExists(sess.Result, sess.PinnedFindingID) {
		return fmt.Errorf("chat: finding %q not found in review %s (%d finding(s) available; list ids with the review JSON or omit --finding to discuss the whole review)",
			sess.PinnedFindingID, sess.ReviewID, len(sess.Result.Findings))
	}
	// --repo-root applies to resumed sessions too: it overrides the automatic
	// temporary checkout with a local one (full history, local edits).
	if opts.repoRoot != "" {
		sess.Source.RepoRoot = opts.repoRoot
	}
	if sess.Profile == "" {
		sess.Profile = profileName
	}

	// Build the engine first so context resolution goes through the same
	// preparation pipeline a review uses (path/content filters, generated-file
	// stamping, toolchain capture, context-budget trimming) rather than a raw
	// source fetch that would leak withheld files and blow the context budget.
	// A session created in THIS invocation carries a host the user just chose
	// (e.g. parsed from --url); a resumed session's stored host is checked
	// against the active profile before the profile's token is sent to it.
	trustedHost := created
	source, retrievalEngine, err := a.chatSource(profile, sess.Source, trustedHost)
	if err != nil {
		return err
	}
	if adapter, ok := source.(*glscm.Adapter); ok && !created {
		if err := adapter.RecoverReviewUpdates(ctx, sess.Source.Repo, sess.Source.Identifier); err != nil {
			return err
		}
		reviews, err := adapter.ReviewResults(ctx, sess.Source.Repo, sess.Source.Identifier)
		if err != nil {
			return err
		}
		if current := reviews[sess.ReviewID]; current != nil && !glscm.SameReviewState(sess.Result, current) {
			restored, err := mergeCLIReviewState(sess.Result, current)
			if err != nil {
				return err
			}
			if err := sess.RecordReviewUpdate(restored, "Refreshed from the published GitLab review."); err != nil {
				return err
			}
			sess.ContextOptions = restored.ContextOptions
			sess.Context = nil
			created = true // Persist the refreshed state below; host validation already ran.
		}
	}
	engine, err := a.chatEngine(ctx, profile, source, retrievalEngine, logger)
	if err != nil {
		return err
	}

	// The temporary checkout (when one is prepared below, or during a context
	// refresh) is shared by context preparation and the retrieval tools; it
	// lives until the one-shot turn or REPL ends. Ctrl+C cancels the signal
	// context, chatREPL returns, and this defer removes the clone.
	var co chatCheckout
	defer co.release()

	reviewCtx, refreshed, err := a.chatContext(ctx, engine, source, profile, sess, &co)
	if err != nil {
		return err
	}

	// Tools read from a real checkout only; without one, an empty root would
	// resolve to the process working directory and expose unrelated files. A
	// remote session without --repo-root gets a temporary checkout of the live
	// head (reusing the refresh clone when one happened) — unless tools are
	// disabled (max_tool_calls < 0). Checkout failure degrades to tools-off
	// with a warning: an answer from the diff context beats no conversation.
	// The temp path stays out of sess.Source.RepoRoot, which is persisted.
	toolRoot := sess.Source.RepoRoot
	if toolRoot == "" && model.ReviewMode(sess.Source.Mode) != model.ModeLocal && profile.MaxToolCalls >= 0 {
		req := a.chatReviewRequest(profile, sess.Source, sess.ContextOptions)
		if err := a.chatEnsureCheckout(ctx, source, profile, req, &co); err != nil {
			a.warnf("chat: could not prepare a checkout for the retrieval tools (continuing without them): %v", err)
		}
		toolRoot = co.root
	}
	tools := chatToolset(toolRoot)

	// --no-session is honored here too, not only for post-review auto-saves:
	// the user asked for nothing to be persisted, so turns run in memory only
	// and nothing new is written to the store (which may not even be open).
	saveSession := func() {
		if a.noSession || store == nil {
			return
		}
		if err := store.Save(sess); err != nil {
			a.warnf("chat: could not save session (review and conversation changes may be lost on resume): %v", err)
		}
	}
	if created || refreshed {
		saveSession()
	}

	updates := &cliChatUpdates{completed: make(chan cliUpdateCompletion, 1)}
	updates.run = func(ctx context.Context, input cliUpdateInput) cliUpdateCompletion {
		return a.runCLIReviewUpdate(ctx, profile, input, trustedHost)
	}
	defer updates.stop()
	refreshTools := false
	var lastUpdateErr error
	applyUpdate := func(completion cliUpdateCompletion) error {
		updates.pending = false
		message, applyErr := completion.Message, completion.Err
		if completion.Result != nil && applyErr == nil {
			applyErr = sess.RecordReviewUpdate(completion.Result, completion.Reason)
			if applyErr == nil && completion.Result.ContextOptions != nil {
				sess.ContextOptions = completion.Result.ContextOptions
			}
			if applyErr == nil && completion.Context != nil {
				sess.Context = completion.Context
				sess.ContextHeadSHA, sess.ContextBaseSHA = completion.Context.DiffHeadSHA, completion.Context.DiffBaseSHA
				reviewCtx = completion.Context
				co.release()
				refreshTools = true
			}
		}
		if applyErr != nil {
			message = "Review update could not complete: " + applyErr.Error()
		}
		msg := session.FromLLM(llm.Message{Role: "assistant", Content: message})
		msg.Tokens = &completion.Tokens
		sess.Append(msg)
		saveSession()
		fmt.Fprintln(os.Stdout, "\n"+term.Plain(message)) //nolint:errcheck // stdout write; correction has already completed
		lastUpdateErr = applyErr
		return applyErr
	}
	drainUpdate := func() {
		select {
		case completion := <-updates.completed:
			_ = applyUpdate(completion)
		default:
		}
	}
	finishUpdate := func() error {
		if !updates.pending {
			return lastUpdateErr
		}
		select {
		case completion := <-updates.completed:
			return applyUpdate(completion)
		case <-ctx.Done():
			updates.stop()
			select {
			case completion := <-updates.completed:
				_ = applyUpdate(completion)
			default:
			}
			return ctx.Err()
		}
	}
	turn := func(question string) error {
		drainUpdate()
		if refreshTools {
			toolRoot = sess.Source.RepoRoot
			if toolRoot == "" && model.ReviewMode(sess.Source.Mode) != model.ModeLocal && profile.MaxToolCalls >= 0 {
				if err := a.chatEnsureCheckout(ctx, source, profile, a.chatReviewRequest(profile, sess.Source, sess.ContextOptions), &co); err != nil {
					a.warnf("chat: could not refresh retrieval checkout: %v", err)
				}
				toolRoot = co.root
			}
			tools = chatToolset(toolRoot)
			refreshTools = false
		}

		question = strings.TrimSpace(question)
		if question == "" {
			return nil
		}
		sess.Append(session.UserMessage(question))
		// A review published by another user can be discussed but not
		// corrected: the notes that carry it are theirs. Withholding the
		// handler is what takes the tool out of the discussion.
		var updateReview func(context.Context, review.ReviewUpdateSignal) (review.ReviewUpdateToolResult, error)
		if !a.chatReviewReadOnly {
			updateReview = updates.handler(cliUpdateInput{Source: sess.Source, ContextOptions: sess.ContextOptions, Result: sess.Result, Messages: sess.Conversation(), Question: question})
		}
		res, err := engine.Discuss(ctx, review.DiscussRequest{
			UpdateReview:             updateReview,
			ReviewCtx:                reviewCtx,
			Result:                   sess.Result,
			PinnedFindingID:          sess.PinnedFindingID,
			Messages:                 sess.Conversation(),
			RepoRoot:                 toolRoot,
			Tools:                    tools,
			DiffFormat:               profile.DiffFormat,
			DisableSuggestions:       profile.DisableSuggestions,
			DisableParallelToolCalls: a.disableParallelToolCalls,
			MaxToolCalls:             profile.MaxToolCalls,
			MaxDuplicateToolCalls:    profile.MaxDuplicateToolCalls,
			MaxOutputRetries:         profile.MaxOutputRetries,
			MaxReasoningSeconds:      profile.MaxReasoningSeconds,
		})
		if err == nil && strings.TrimSpace(res.Reply) == "" {
			// A successful-but-blank completion is a model failure, not an answer:
			// persisting it would save the unanswered question, print nothing, and
			// leave the next attempt with consecutive user turns.
			err = fmt.Errorf("chat: discussion agent returned an empty reply")
		}
		if err != nil {
			updates.discardReservation()
			// Drop the unanswered question so a retried turn does not leave two
			// consecutive user messages in the transcript.
			sess.Messages = sess.Messages[:len(sess.Messages)-1]
			return err
		}
		for _, m := range res.NewMessages {
			sess.Append(session.FromLLM(m))
		}
		saveSession()
		// LLM output is untrusted for terminal purposes: strip control characters
		// so a reply cannot smuggle escape sequences into the user's terminal.
		fmt.Fprintln(os.Stdout, term.Plain(res.Reply)) //nolint:errcheck // stdout write; nothing actionable on failure
		updates.start(ctx)
		drainUpdate()
		return nil
	}

	question := strings.TrimSpace(strings.Join(args, " "))
	if question != "" {
		if err := turn(question); err != nil {
			return err
		}
		return finishUpdate()
	}
	if !term.IsTerminal(os.Stdin) {
		return fmt.Errorf("chat: no question given and stdin is not a terminal; pass a question argument for one-shot use")
	}
	err = a.chatREPL(ctx, sess, turn, updates.completed, func(completion cliUpdateCompletion) { _ = applyUpdate(completion) })
	return errors.Join(err, finishUpdate())
}

// chatREPL runs the interactive loop, printing session context and the pinned
// opener once before reading questions until EOF, an exit command, or ctx
// cancellation. Ctx must be observed here: a Ctrl+C mid-turn cancels the
// command context permanently, so without these checks every later turn would
// fail with "context canceled" and the session would zombie until /exit. Every
// value echoed here can originate outside this process (markers, saved JSON,
// model output), so it is control-stripped before touching the terminal.
func (a *app) chatREPL(ctx context.Context, sess *session.Session, turn func(string) error, completed <-chan cliUpdateCompletion, apply func(cliUpdateCompletion)) error {
	fmt.Fprintf(os.Stderr, "Discussing review %s", term.PlainLine(sess.ReviewID))
	if sess.Source.Repo != "" {
		fmt.Fprintf(os.Stderr, " on %s", term.PlainLine(sess.Source.Repo))
		if sess.Source.Identifier > 0 {
			fmt.Fprintf(os.Stderr, "!%d", sess.Source.Identifier)
		}
	}
	fmt.Fprintf(os.Stderr, " (session %s). Type your question, or /exit to quit.\n", term.PlainLine(sess.ID))
	if a.chatReviewReadOnly {
		// Said once, up front: the reason a correction is not on offer is not
		// something to discover by asking for one.
		fmt.Fprintln(os.Stderr,
			"This review was published by another user, so it can be discussed but not corrected from here.")
	}
	if sess.PinnedFindingID != "" {
		if opener := review.DiscussOpener(sess.Result, sess.PinnedFindingID); opener != "" {
			fmt.Fprintf(os.Stderr, "\n%s\n", term.Plain(opener))
		}
	}
	// Stdin is read in a goroutine so the idle prompt can select on ctx too:
	// the root context comes from signal.NotifyContext, and Ctrl+C at the
	// prompt cancels ctx WITHOUT interrupting a blocking stdin read — waiting
	// on Scan directly would leave the process stuck until another line or
	// EOF. The reader goroutine may stay blocked on stdin when ctx ends the
	// loop; the command returns and process exit reaps it.
	lines := make(chan string)
	scanDone := make(chan error, 1)
	go func() {
		scanner := bufio.NewScanner(os.Stdin)
		scanner.Buffer(make([]byte, 0, 64*1024), 8*1024*1024)
		for scanner.Scan() {
			select {
			case lines <- scanner.Text():
			case <-ctx.Done():
				return
			}
		}
		scanDone <- scanner.Err()
	}()
	for {
		fmt.Fprint(os.Stderr, "\n> ")
		var line string
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-scanDone:
			return err // EOF or read error
		case completion := <-completed:
			apply(completion)
			continue
		case line = <-lines:
		}
		line = strings.TrimSpace(line)
		switch line {
		case "":
			continue
		case "/exit", "/quit", "/q":
			return nil
		}
		if err := turn(line); err != nil {
			// A canceled context ends the REPL (the cancellation is permanent —
			// printing it once per turn would loop uselessly)...
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return err
			}
			// ...while ordinary turn errors are shown and the loop continues.
			// Errors can embed upstream response text; strip control characters.
			fmt.Fprintf(os.Stderr, "error: %v\n", term.Plain(err.Error()))
		}
	}
}

// validateChatSourceFlags rejects flag combinations that would silently target
// the wrong session: more than one source selector at once (the dispatch in
// resolveChatSession would let the first one win), or GitLab selectors without
// GitLab mode (they would be ignored and the latest saved session — possibly an
// unrelated review — would be discussed instead).
func validateChatSourceFlags(opts chatOptions) error {
	gitlabMode := opts.gitlab || opts.replyDiscussion != ""
	var modes []string
	if opts.sessionID != "" {
		modes = append(modes, "--session")
	}
	if opts.fromJSON != "" {
		modes = append(modes, "--from-json")
	}
	if gitlabMode {
		if opts.gitlab {
			modes = append(modes, "--gitlab")
		} else {
			modes = append(modes, "--reply-discussion")
		}
	}
	if len(modes) > 1 {
		return fmt.Errorf("chat: %s select different session sources; pass exactly one", strings.Join(modes, " and "))
	}
	// --url fully determines the project, IID, and host; combined with --repo or
	// --id it would silently overwrite the explicit values, so a stale URL could
	// read or post on the wrong MR and send the token to the wrong host. Same
	// policy as `gitlab mr`.
	if strings.TrimSpace(opts.rawURL) != "" {
		if opts.repo != "" {
			return fmt.Errorf("chat: --url can not be combined with --repo")
		}
		if opts.mrID != 0 {
			return fmt.Errorf("chat: --url can not be combined with --id")
		}
	}
	if !gitlabMode {
		var stray []string
		if strings.TrimSpace(opts.rawURL) != "" {
			stray = append(stray, "--url")
		}
		if opts.repo != "" {
			stray = append(stray, "--repo")
		}
		if opts.mrID != 0 {
			stray = append(stray, "--id")
		}
		if opts.selectMR {
			stray = append(stray, "--"+selectFlagName)
		}
		if opts.reviewID != "" {
			stray = append(stray, "--review-id")
		}
		if len(stray) > 0 {
			return fmt.Errorf("chat: %s only apply to a GitLab session; add --gitlab (or --reply-discussion)", strings.Join(stray, ", "))
		}
	}
	// The thread-reply mode is spawned by the daemon and never has a terminal,
	// so a picker there could only hang: the thread names its own MR.
	if opts.selectMR && opts.replyDiscussion != "" {
		return fmt.Errorf("chat: --%s can not be combined with --reply-discussion", selectFlagName)
	}
	// --reply-note is meaningful only with --reply-discussion, and the reply
	// path derives its pin and review from the thread's own marker, so
	// --finding/--review-id there would be silently ignored — reject instead.
	if opts.replyNote != 0 && opts.replyDiscussion == "" {
		return fmt.Errorf("chat: --reply-note requires --reply-discussion")
	}
	if opts.replyDiscussion != "" {
		if opts.findingID != "" {
			return fmt.Errorf("chat: --finding can not be combined with --reply-discussion (the pin comes from the thread's marker)")
		}
		if opts.reviewID != "" {
			return fmt.Errorf("chat: --review-id can not be combined with --reply-discussion (the review comes from the thread's marker)")
		}
	}
	return nil
}

// chatNeedsStore reports whether this invocation must open the session store:
// it loads from it (--session, or the default latest-session source), or it
// will persist turns (persistence enabled). An ephemeral chat from an external
// source (--no-session with --from-json or --gitlab) needs no store.
func chatNeedsStore(opts chatOptions, noSession bool) bool {
	loadsFromStore := opts.sessionID != "" || (opts.fromJSON == "" && !opts.gitlab)
	return loadsFromStore || !noSession
}

// resolveChatSession loads or creates the session for this invocation. The bool
// reports whether a new session was created (so the caller persists it). store
// may be nil only when the selected source does not read from it (guaranteed by
// chatNeedsStore).
func (a *app) resolveChatSession(ctx context.Context, store *session.Store, profile config.Profile, opts chatOptions) (*session.Session, bool, error) {
	switch {
	case opts.sessionID != "":
		sess, err := store.Load(opts.sessionID)
		return sess, false, err
	case opts.fromJSON != "":
		sess, err := a.chatSessionFromJSON(ctx, opts)
		return sess, true, err
	case opts.gitlab:
		sess, err := a.chatSessionFromGitLab(ctx, profile, opts)
		return sess, true, err
	default:
		sess, err := store.Latest()
		if err != nil {
			return nil, false, err
		}
		if sess == nil {
			return nil, false, fmt.Errorf("chat: no saved sessions; start one with --from-json, --gitlab, or run a review first")
		}
		return sess, false, nil
	}
}

// chatSessionFromJSON builds a session from a saved review result. The result's
// own metadata (mode, repo, refs) reconstructs the source so the diff can be
// re-resolved at chat time.
func (a *app) chatSessionFromJSON(ctx context.Context, opts chatOptions) (*session.Session, error) {
	data, err := os.ReadFile(opts.fromJSON)
	if err != nil {
		return nil, fmt.Errorf("chat: reading %s: %w", opts.fromJSON, err)
	}
	var result model.ReviewResult
	if err := json.Unmarshal(data, &result); err != nil {
		return nil, fmt.Errorf("chat: parsing %s: %w", opts.fromJSON, err)
	}
	sess := session.New()
	sess.Result = &result
	sess.ReviewID = result.ReviewID
	sess.Model = result.Model
	sess.PinnedFindingID = opts.findingID
	// Present when the JSON came from an MR/PR-reassembled result; pipeline
	// output leaves it nil and the current configuration applies.
	sess.ContextOptions = result.ContextOptions
	sess.Source = describeLocalSource(ctx, sourceFromResult(&result, opts.repoRoot))
	return sess, nil
}

// chatSessionFromGitLab builds a session by reassembling the review from the
// hidden carrier markers on an MR's notes.
func (a *app) chatSessionFromGitLab(ctx context.Context, profile config.Profile, opts chatOptions) (*session.Session, error) {
	target, err := a.resolveRequestTarget(requestSelectors{
		repo:   opts.repo,
		id:     opts.mrID,
		rawURL: strings.TrimSpace(opts.rawURL),
		pick:   opts.selectMR,
	}, glscm.Forge.ParseRequestURL, "chat", "merge request")
	if err != nil {
		return nil, err
	}
	project := target.Repo
	apiBaseURL := firstNonEmpty(target.BaseURL, profile.GitLabBaseURL)
	client := glscm.NewClient(apiBaseURL, profile.GitLabToken)
	mrID := target.ID
	if mrID == 0 {
		if mrID, err = a.pickOpenRequest(ctx, project, openRequestList{
			noun:   "merge request",
			marker: "!",
			list: func(ctx context.Context) ([]model.OpenRequest, error) {
				return client.ListOpenMRs(ctx, project)
			},
		}); err != nil {
			return nil, err
		}
	}
	adapter := glscm.NewAdapter(client, profile.AssetBaseURL)
	if err := adapter.RecoverReviewUpdates(ctx, project, mrID); err != nil {
		return nil, err
	}
	var (
		reviews map[string]*model.ReviewResult
		mine    map[string]bool
		err2    error
	)
	if opts.anyMarkerAuthor {
		reviews, mine, err2 = adapter.ReviewResultsWithOwnership(ctx, project, mrID)
	} else {
		reviews, err2 = adapter.ReviewResults(ctx, project, mrID)
	}
	if err2 != nil {
		return nil, fmt.Errorf("chat: reading MR reviews: %w", err2)
	}
	result, err := pickReview(reviews, opts.reviewID, "merge request")
	if err != nil {
		return nil, fmt.Errorf("chat: %w", err)
	}
	if opts.anyMarkerAuthor && !mine[result.ReviewID] {
		// The notes that carry this review belong to another user, so nothing
		// here can rewrite them: the correction tool is withheld rather than
		// offered and then failing on the first turn that uses it.
		a.chatReviewReadOnly = true
	}
	sess := session.New()
	sess.Result = result
	sess.ReviewID = result.ReviewID
	sess.Model = result.Model
	sess.PinnedFindingID = opts.findingID
	// The carrier envelope records the review's context-shaping options; using
	// them (instead of the current configuration) keeps a context rebuild from
	// reintroducing files the review deliberately withheld. Nil for envelopes
	// written before the field existed — the current config is then the best
	// available fallback.
	sess.ContextOptions = result.ContextOptions
	if opts.withComments {
		sess.ContextOptions = withRequestComments(sess.ContextOptions)
		// For a review that carried no options, the request is built from the
		// current configuration, where this is the flag that asks for them.
		a.includeComments = true
	}
	sess.Source = session.Source{
		Mode:       string(model.ModeGitLab),
		Repo:       project,
		Identifier: mrID,
		// The effective host, not just the --url-parsed one, so resuming in a
		// fresh process (where a one-off --gitlab-base-url is gone) still talks
		// to the same server.
		BaseURL:  apiBaseURL,
		RepoRoot: opts.repoRoot,
	}
	return sess, nil
}

// withRequestComments turns the request's discussion on in a copy of the
// review's context options, so the conversation on the MR reaches the chat
// without the review's own envelope (which the result still points at) being
// rewritten.
//
// A review published before context options were carried has none, and nil is
// how a session says "use the current configuration": chatReviewRequest takes
// any non-nil options as the whole truth, so returning a bare one here would
// replace the profile's path and content filters, its commit and full-file
// settings and its context budget with zeros — and could pull in files the
// profile excludes. Nil therefore stays nil, and the caller asks for the
// comments the way the command line does (a.includeComments), which is exactly
// the branch chatReviewRequest takes for a session without options.
func withRequestComments(opts *session.ContextOptions) *session.ContextOptions {
	if opts == nil {
		return nil
	}
	updated := *opts
	updated.IncludeComments = true
	return &updated
}

// pickReview selects one review from those reassembled on a merge/pull request,
// which noun names in its errors (the caller adds its own command prefix). An explicit id
// wins; otherwise the NEWEST review by its carried creation timestamp is chosen
// — after a re-review the latest run is what the user wants to discuss, even
// when it has fewer findings than an older run. Reviews without a timestamp
// (markers written before timestamps existed) lose to any timestamped review;
// remaining ties fall back to most findings, then lexicographic id, for
// determinism.
func pickReview(reviews map[string]*model.ReviewResult, reviewID, noun string) (*model.ReviewResult, error) {
	if len(reviews) == 0 {
		return nil, fmt.Errorf("no complete nickpit review found on the %s (no markers, or a publish is still in progress)", noun)
	}
	if reviewID != "" {
		if r, ok := reviews[reviewID]; ok {
			return r, nil
		}
		return nil, fmt.Errorf("review id %q not found on the %s (or its carrier data is incomplete)", reviewID, noun)
	}
	ids := make([]string, 0, len(reviews))
	for id := range reviews {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	best := reviews[ids[0]]
	for _, id := range ids[1:] {
		candidate := reviews[id]
		switch {
		case candidate.CreatedAt.After(best.CreatedAt):
			best = candidate
		case candidate.CreatedAt.Equal(best.CreatedAt) && len(candidate.Findings) > len(best.Findings):
			best = candidate
		}
	}
	return best, nil
}

// sourceFromResult reconstructs a session source from a review result's metadata.
// ReviewResult.BaseURL is the LLM endpoint, not the SCM API URL, so it is
// deliberately not copied here; the SCM URL is resolved from the profile at chat
// time. RepoRoot is only meaningful for a local session (a remote review's
// checkout is a temporary clone that no longer exists).
func sourceFromResult(result *model.ReviewResult, repoRoot string) session.Source {
	mode, submode := result.Mode, ""
	if idx := strings.Index(mode, ":"); idx >= 0 {
		mode, submode = mode[:idx], mode[idx+1:]
	}
	if mode == string(model.ModeLocal) && repoRoot == "" {
		if wd, err := os.Getwd(); err == nil {
			repoRoot = wd
		}
	} else if mode != string(model.ModeLocal) {
		repoRoot = "" // remote checkouts are temporary; do not persist a stale path
	}
	return session.Source{
		Mode:       mode,
		Submode:    submode,
		Repo:       result.Repo,
		Identifier: result.Identifier,
		BaseRef:    result.BaseRef,
		HeadRef:    result.HeadRef,
		RepoRoot:   repoRoot,
	}
}

// chatContext returns the review context for a session, preferring the cached
// snapshot and recreating the diff when it is missing or stale. For GitLab
// sessions the MR's live head AND diff-base SHAs are compared against the SHAs
// the cache was built at, so a resumed chat picks up new commits and also an MR
// retargeting (base moved, head unchanged — the diff still changes). Local and
// GitHub sessions use the cache when present: a local diff may no longer be
// reproducible (the working tree moved on), and GitHub staleness detection
// lands with the GitHub chat front-end. refreshed reports that the session's
// cache was updated and should be saved.
func (a *app) chatContext(ctx context.Context, engine *review.Engine, source model.ReviewSource, profile config.Profile, sess *session.Session, co *chatCheckout) (reviewCtx *model.ReviewContext, refreshed bool, err error) {
	refresh := sess.Context == nil
	req := a.chatReviewRequest(profile, sess.Source, sess.ContextOptions)
	// cachedContext hands back the stored context, and is the only way this
	// function returns one. The overlay, --disable-project-context and the
	// repository's own file are current configuration rather than properties of
	// the cached snapshot, so every cached return has to re-apply them: a resumed
	// chat is then told what a review run today would be told, and disabling can
	// take back what the cache already holds.
	cachedContext := func() (*model.ReviewContext, bool, error) {
		engine.ApplyProjectContext(ctx, sess.Context, req)
		return sess.Context, false, nil
	}
	if adapter, ok := source.(*glscm.Adapter); ok && model.ReviewMode(sess.Source.Mode) == model.ModeGitLab &&
		sess.Source.Repo != "" && sess.Source.Identifier > 0 {
		status, err := adapter.Client().FetchMRStatusByPath(ctx, sess.Source.Repo, sess.Source.Identifier)
		switch {
		case err != nil:
			// The status probe is a freshness optimization. Without a cache the
			// error is fatal (resolution needs the same API anyway); with one,
			// fall back to the cached context.
			if sess.Context == nil {
				return nil, false, fmt.Errorf("chat: checking MR status: %w", err)
			}
			a.logf(ctx, "chat: MR status check failed, using cached context: %v", err)
		case sess.Context == nil || sess.ContextHeadSHA != status.HeadSHA || sess.ContextBaseSHA != status.BaseSHA:
			refresh = true
		}
	}
	if !refresh {
		return cachedContext()
	}
	reviewCtx, err = a.chatPrepareContext(ctx, engine, source, profile, req, co)
	if err != nil {
		// A refresh failure must not block the chat when a cached context exists:
		// stale-but-real context beats no conversation. Without a cache the error
		// is fatal.
		if sess.Context != nil {
			a.logf(ctx, "chat: context refresh failed, using cached context: %v", err)
			return cachedContext()
		}
		return nil, false, fmt.Errorf("chat: resolving review context: %w", err)
	}
	sess.Context = reviewCtx
	// Record the refreshed diff identity from the resolved context itself (more
	// accurate than the earlier status probe if the MR moved in between).
	if reviewCtx.DiffHeadSHA != "" || reviewCtx.DiffBaseSHA != "" {
		sess.ContextHeadSHA = reviewCtx.DiffHeadSHA
		sess.ContextBaseSHA = reviewCtx.DiffBaseSHA
	}
	return reviewCtx, true, nil
}

// chatCheckout holds the invocation-scoped temporary checkout shared by
// context preparation and the retrieval tools. Its path must never be
// persisted: the checkout is deleted when the invocation ends, so a stored
// path would dangle on resume. release is safe on the zero value and after
// repeated calls.
type chatCheckout struct {
	root    string
	cleanup func()
}

func (c *chatCheckout) release() {
	if c.cleanup != nil {
		c.cleanup()
	}
	c.root, c.cleanup = "", nil
}

// chatEnsureCheckout prepares the shared temporary checkout of the session's
// live head, storing it in co. It is idempotent — a checkout already held
// (e.g. cloned for a context refresh) is reused — and a source that cannot
// resolve checkouts leaves co empty without error. The caller owns co and
// releases it when the invocation ends (one-shot turn done, REPL exited,
// reply posted).
func (a *app) chatEnsureCheckout(ctx context.Context, source model.ReviewSource, profile config.Profile, req model.ReviewRequest, co *chatCheckout) error {
	if co.root != "" {
		return nil
	}
	remote, ok := source.(model.RemoteCheckoutSource)
	if !ok {
		return nil
	}
	spec, err := remote.ResolveCheckout(ctx, req)
	if err != nil {
		return err
	}
	prepare := a.prepareCheckout
	if prepare == nil {
		prepare = git.NewCheckoutManager().Prepare
	}
	root, cleanup, err := prepare(ctx, *spec, git.CheckoutOptions{
		Workdir:     profile.Workdir,
		Credentials: checkoutCredentials(req.Mode, profile),
	})
	if err != nil {
		return err
	}
	co.root, co.cleanup = root, cleanup
	return nil
}

// chatPrepareContext prepares a review context through the review pipeline. A
// remote session normally has no checkout, but the review being discussed had
// one under the same conditions resolveRepoRoot uses — and preparation depends
// on it: content filters need file contents, and toolchain capture (which
// selects version-gated styleguides) needs manifests. So the review's checkout
// condition is mirrored here: a temporary remote checkout is prepared into co,
// keeping the rebuilt context (toolchain versions, styleguide gating,
// filtering) aligned with the review being discussed. The checkout stays in co
// so the retrieval tools can read from it for the rest of the invocation — the
// caller releases it — but its path never leaks into the returned context,
// which may be persisted.
func (a *app) chatPrepareContext(ctx context.Context, engine *review.Engine, source model.ReviewSource, profile config.Profile, req model.ReviewRequest, co *chatCheckout, controls ...chatMessageControls) (*model.ReviewContext, error) {
	maxToolCalls := req.MaxToolCalls
	if maxToolCalls == 0 {
		maxToolCalls = profile.MaxToolCalls
	}
	// Inverse of resolveRepoRoot's skip condition: the review skipped its
	// checkout only when nothing needed one.
	needsCheckout := req.IncludeFullFiles || hasContentFilters(req) || maxToolCalls >= 0
	tempCheckout := false
	if req.RepoRoot == "" && req.Mode != model.ModeLocal && needsCheckout {
		if err := a.chatEnsureCheckout(ctx, source, profile, req, co); err != nil {
			return nil, err
		}
		if co.root != "" {
			req.RepoRoot = co.root
			tempCheckout = true
		}
	}
	reviewCtx, err := engine.PrepareContext(ctx, req)
	if err != nil {
		return nil, err
	}
	if tempCheckout {
		reviewCtx.CheckoutRoot = ""
	}
	stripChatControlsFromReviewComments(reviewCtx, resolveChatMessageControls(controls))
	return reviewCtx, nil
}

// chatReviewRequest builds the request used to re-resolve the review context
// from a session source. When the review's context options were recorded (in
// the session file, or in the SCM review envelope for MR-reassembled chats)
// they win over the current invocation's flags and profile, so a refresh
// recreates the SAME filtered context the review used (e.g. a review run with
// --include-comments=false must not refresh with comments added back). opts is
// nil only for legacy sources without recorded options (old envelopes, old
// JSON), which fall back to the current configuration — the best available.
func (a *app) chatReviewRequest(profile config.Profile, src session.Source, opts *session.ContextOptions) model.ReviewRequest {
	req := model.ReviewRequest{
		Mode:         model.ReviewMode(src.Mode),
		Submode:      src.Submode,
		RepoRoot:     src.RepoRoot,
		Repo:         src.Repo,
		Identifier:   src.Identifier,
		BaseRef:      src.BaseRef,
		HeadRef:      src.HeadRef,
		MaxToolCalls: profile.MaxToolCalls,
	}
	if opts != nil {
		req.IncludeComments = opts.IncludeComments
		req.IncludeCommits = opts.IncludeCommits
		req.IncludeFullFiles = opts.IncludeFullFiles
		req.IncludePaths = opts.IncludePaths
		req.ExcludePaths = opts.ExcludePaths
		req.IncludeContent = opts.IncludeContent
		req.ExcludeContent = opts.ExcludeContent
		req.MaxContextTokens = opts.MaxContextTokens
		req.DiffFormat = model.DiffFormat(opts.DiffFormat)
	} else {
		req.IncludeComments = a.includeComments
		req.IncludeCommits = a.includeCommits
		req.IncludeFullFiles = a.includeFullFiles
		req.IncludePaths = profile.IncludePaths
		req.ExcludePaths = profile.ExcludePaths
		req.IncludeContent = profile.IncludeContent
		req.ExcludeContent = profile.ExcludeContent
		req.MaxContextTokens = profile.MaxContextTokens
		req.DiffFormat = profile.DiffFormat
	}
	if req.DiffFormat == "" {
		req.DiffFormat = profile.DiffFormat
	}
	return req
}

// chatSource builds the review source and retrieval engine for a session source.
// The SCM API URL is never ReviewResult.BaseURL (the LLM endpoint). trustedHost
// marks src.BaseURL as chosen explicitly in THIS invocation (a session just
// created from --url); a host merely restored from a stored session is not
// trusted with the active profile's token — see the mismatch check below.
func (a *app) chatSource(profile config.Profile, src session.Source, trustedHost bool) (model.ReviewSource, retrieval.Engine, error) {
	switch model.ReviewMode(src.Mode) {
	case model.ModeLocal:
		root := src.RepoRoot
		if root == "" {
			wd, err := os.Getwd()
			if err != nil {
				return nil, nil, err
			}
			root = wd
		}
		return git.NewLocalSource(root), retrieval.NewLocalEngine(), nil
	}
	f, ok := forges.All.Lookup(model.ReviewMode(src.Mode))
	if !ok {
		return nil, nil, fmt.Errorf("chat: unsupported session mode %q", src.Mode)
	}
	token, profileBaseURL := forges.Credentials(f, profile)
	apiBaseURL := profileBaseURL
	if err := requireBaseURL(f, firstNonEmpty(src.BaseURL, profileBaseURL)); err != nil {
		return nil, nil, fmt.Errorf("chat: %w", err)
	}
	if f.ConfigurableBaseURL() {
		// The token always comes from the active profile and belongs to the
		// profile's host. Sending it to a DIFFERENT host restored from a stored
		// session would disclose it to another server, so a mismatch fails with
		// the choice spelled out rather than silently picking either host. An
		// explicit --<mode>-base-url is an informed override and wins (the
		// profile's base URL already carries it).
		apiBaseURL = firstNonEmpty(src.BaseURL, profileBaseURL)
		override := a.forgeBaseURL(f.Mode())
		if !trustedHost && override == "" && src.BaseURL != "" &&
			f.NormalizeBaseURL(src.BaseURL) != f.NormalizeBaseURL(profileBaseURL) {
			if f.NormalizeBaseURL(profileBaseURL) == "" {
				return nil, nil, fmt.Errorf("chat: session was created against %s host %s, but the active profile configures no %s host; select the session's profile, set %s_base_url, or pass --%s-base-url (with a matching token) to choose the host explicitly",
					f.Name(), f.NormalizeBaseURL(src.BaseURL), f.Name(), f.Mode(), f.Mode())
			}
			return nil, nil, fmt.Errorf("chat: session was created against %s host %s, but the active profile targets %s and its token belongs there; select the session's profile, or pass --%s-base-url (with a matching token) to choose the host explicitly",
				f.Name(), f.NormalizeBaseURL(src.BaseURL), f.NormalizeBaseURL(profileBaseURL), f.Mode())
		}
		// On resume an explicit --<mode>-base-url wins over the stored host. A
		// just-created session's host already incorporates the override
		// (chatSessionFromGitLab falls back to the profile host, which carries
		// it), so it is left as chosen.
		if override != "" && !trustedHost {
			apiBaseURL = profileBaseURL
		}
	}
	return f.NewSource(apiBaseURL, token, profile.AssetBaseURL), retrieval.NewLocalEngine(), nil
}

// sameLLMEndpoint compares two LLM endpoint URLs ignoring insignificant
// differences (surrounding whitespace, trailing slash). Two empty values both
// mean the client default and match.
func sameLLMEndpoint(a, b string) bool {
	return model.SameEndpoint(a, b)
}

// chatToolset returns the discussion agent's tool set for a session: all reviewer
// tools when repoRoot is a real directory the retrieval layer can read, or an
// explicit empty (disabled) set otherwise. An empty root would resolve to the
// process working directory and let tools inspect unrelated files, so tools stay
// off until a real checkout is provided (the automatic temporary checkout for
// remote sessions, or --repo-root).
func chatToolset(repoRoot string) []llm.ToolDefinition {
	if repoRoot == "" {
		return []llm.ToolDefinition{}
	}
	if info, err := os.Stat(repoRoot); err != nil || !info.IsDir() {
		return []llm.ToolDefinition{}
	}
	return nil // nil => Discuss enables all reviewer tools
}

// chatEngine builds a review engine wired for the discussion agent, mirroring
// runReview's engine setup: rate-limit backoff, search-tool optimization, and —
// crucially — the user-configured additional styleguides and project context,
// resolved from the current configuration so the chat's rules and background
// match what a review run today would use.
func (a *app) chatEngine(ctx context.Context, profile config.Profile, source model.ReviewSource, retrievalEngine retrieval.Engine, logger *logging.Logger) (*review.Engine, error) {
	additionalGuides, err := styleguide.Resolve(ctx, profile.StyleGuides, profile.Workdir)
	if err != nil {
		return nil, err
	}
	projectContextOverlay, err := projectcontext.Resolve(ctx, profile.ProjectContext, profile.Workdir)
	if err != nil {
		return nil, err
	}
	// Discussion uses the primary model. Callers running an update workflow
	// additionally configure its small client for the summarization stage.
	client := newLLMClient(profile, logger)
	engine := review.NewEngine(source, client, retrievalEngine, profile)
	engine.SetLogger(logger)
	engine.SetSearchToolOptimization(!a.disableSearchToolOptimization)
	engine.SetAdditionalStyleGuides(additionalGuides)
	engine.SetDisabledStyleGuides(profile.DisableStyleGuides)
	engine.SetProjectContextOverlay(projectContextOverlay)
	engine.SetDisableRepoProjectContext(profile.DisableProjectContext)
	return engine, nil
}

// runChatGitLabReply answers a GitLab discussion thread and posts the reply back
// into it. It is non-interactive and self-contained: it reads the thread, gates
// on the thread's root marker (a thread nickpit did not start is a quiet no-op),
// reassembles the review by id from the MR notes, rebuilds the context from the
// live MR, runs one discussion turn seeded with the thread, and posts the answer.
func (a *app) runChatGitLabReply(ctx context.Context, profile config.Profile, opts chatOptions, execution *chatUpdateExecution) error {
	project, mrID, baseURL := opts.repo, opts.mrID, ""
	if strings.TrimSpace(opts.rawURL) != "" {
		var err error
		project, mrID, baseURL, err = glscm.Forge.ParseRequestURL(opts.rawURL)
		if err != nil {
			return err
		}
	}
	if project == "" || mrID <= 0 {
		return fmt.Errorf("chat --reply-discussion requires --url or both --repo and --id")
	}
	apiBaseURL := firstNonEmpty(baseURL, profile.GitLabBaseURL)
	client := glscm.NewClient(apiBaseURL, profile.GitLabToken)
	adapter := glscm.NewAdapter(client, profile.AssetBaseURL)

	logger := a.newLogger()
	// a.logf routes through a.logger; wire it so warnings are not dropped.
	a.logger = logger
	logger.LogVersion(ctx)

	// Carrier markers are only encoded, not authenticated, so provenance is
	// verified against the token's own user: the bot that posted the review. A
	// failed lookup fails closed rather than risking an attacker-opened thread
	// triggering paid chat calls.
	user, err := client.CurrentUser(ctx)
	if err != nil {
		return fmt.Errorf("chat: resolving token user for thread verification: %w", err)
	}
	botUserID := user.ID
	if err := adapter.RecoverReviewUpdates(ctx, project, mrID); err != nil {
		return fmt.Errorf("chat: recovering pending review update: %w", err)
	}

	notes, err := discussionWithFallbacks(ctx, client, project, mrID, opts.replyDiscussion, botUserID)
	if err != nil {
		return fmt.Errorf("chat: reading thread: %w", err)
	}
	if len(notes) == 0 {
		return nil
	}
	// Quiet no-ops so the daemon can spawn this for any thread reply without
	// producing noise: the thread must have been started by the bot itself and
	// its root note must carry a nickpit marker.
	if notes[0].AuthorID != botUserID {
		return nil
	}
	reviewID, findingID, ok := reviewmd.DetectThreadReview(notes[0].Body)
	if !ok {
		return nil
	}
	if execution != nil && reviewID != execution.job.ReviewID {
		return fmt.Errorf("update job's original review no longer matches thread")
	}
	allowed, err := gitLabThreadResponsesAllowed(ctx, client, project, mrID, notes, botUserID, opts.replyMuteEmoji)
	if err != nil {
		return fmt.Errorf("chat: checking response policy: %w", err)
	}
	if !allowed {
		return errChatReplySuppressed
	}
	reviews, err := adapter.ReviewResults(ctx, project, mrID)
	if err != nil {
		return fmt.Errorf("chat: reading MR reviews: %w", err)
	}
	result := reviews[reviewID]
	if result == nil {
		// Also hit while a publish is still in flight: reassembly rejects a
		// review whose declared finding count has not landed yet. The non-zero
		// exit makes the daemon retry, by which time the carriers are usually
		// all posted.
		return fmt.Errorf("chat: review %q not found on MR (its carrier data may be incomplete or still publishing)", reviewID)
	}
	// The thread may pin a finding whose full payload is not on the MR: an
	// oversized finding comment carries only a routing ref, and its fallback
	// carrier note may still be publishing or may have failed to post (legacy
	// envelopes without a finding count are not caught by reassembly's
	// completeness gate). Spending an LLM turn on a pinned id the prompt cannot
	// resolve would answer without the finding — fail retryably instead.
	if findingID != "" && !findingExists(result, findingID) {
		return fmt.Errorf("chat: pinned finding %q not available in review %s (its carrier may be incomplete or still publishing)", findingID, reviewID)
	}
	// The carrier records the model the review actually ran with (including any
	// --model override at review time, or a profile model that has since
	// changed). Answer the thread with that model — mirroring the interactive
	// resume path — unless --model was explicitly passed for this invocation.
	if a.model == "" && result.Model != "" {
		profile = profile.WithModel(result.Model)
	}

	// Answer only when a user question is pending and (when a triggering note id
	// was given) that note is still the latest. When two replies race, or a
	// webhook is redelivered, or --reply-discussion is re-run manually after the
	// bot already answered, the superseded invocation bows out so the thread gets
	// exactly one answer covering the conversation instead of duplicates.
	pending, pendingOK := latestPendingNote(notes, botUserID)
	if execution != nil {
		pending, pendingOK = execution.job.NoteID, true
	}
	if !pendingOK {
		return nil
	}
	if opts.replyNote > 0 && pending != opts.replyNote {
		return nil
	}
	controls := resolveChatMessageControls([]chatMessageControls{{keyword: opts.replyCommandKeyword, skipPhrases: opts.replySkipPhrases}})
	// The webhook body was checked before this child was queued, but the live
	// note can be edited meanwhile: a skip phrase or mute command added beside
	// the question suppresses this turn, and a target edited down to controls
	// only must not select an older prompt still sitting in the thread history.
	// Enforce that HERE — before the engine is built and the LLM turn is paid
	// for — not only at the final pre-post check. This is a suppression, not a
	// completed turn: the parent must release the note's dedup mark so restoring
	// the question and requesting a response on that same note is not discarded
	// as a duplicate.
	if opts.replyNote > 0 && !chatNoteDirectives(notes, opts.replyNote, controls).AllowsReply(opts.replyRequested) {
		return errChatReplySuppressed
	}
	history := chatThreadToMessages(notes, botUserID, controls)
	if findingID != "" {
		history, err = linkedFindingMessages(ctx, client, project, mrID, reviewID, []string{findingID}, notes, pending, botUserID, controls)
		if err != nil {
			return err
		}
	}
	if len(history) == 0 {
		return nil
	}

	engine, err := a.chatEngine(ctx, profile, adapter, retrieval.NewLocalEngine(), logger)
	if err != nil {
		return err
	}
	if execution != nil {
		smallProfile := config.EffectiveSmallProfile(profile)
		engine.SetSmallClient(newLLMClient(smallProfile, logger), smallProfile)
	}
	// Prepare the context through the review pipeline (filters, trimming,
	// toolchain) rather than a raw fetch, so the chat never sees withheld files
	// or an over-budget patch. The review's OWN context options — carried in
	// its envelope — take precedence over the current configuration: this
	// daemon child (or a differently configured terminal profile) must not
	// rebuild a context that reintroduces files the review deliberately
	// withheld. Nil (a legacy envelope) falls back to the current config.
	req := a.chatReviewRequest(profile, session.Source{
		Mode:       string(model.ModeGitLab),
		Repo:       project,
		Identifier: mrID,
		RepoRoot:   opts.repoRoot,
	}, result.ContextOptions)
	if execution != nil {
		// Corrections consume only their selected discussion snapshot.
		req.IncludeComments = false
	}
	// The checkout prepared for context preparation is kept until the reply is
	// posted so the retrieval tools can read from it (the clone this reply
	// already paid for context filters and toolchain capture). An explicit
	// --repo-root wins; without a checkout — tools disabled, or nothing needed
	// one — the tools stay off. co.root is gated on max_tool_calls >= 0: a
	// clone made for content filters alone must not enable tools the user
	// disabled.
	var co chatCheckout
	defer co.release()
	reviewCtx, err := a.chatPrepareContext(ctx, engine, adapter, profile, req, &co, controls)
	if err != nil {
		if execution != nil {
			return err
		}
		// A context-preparation failure (often a remote checkout that could not
		// be cloned, or content filters/toolchain capture that could not read
		// the MR) leaves the author's question unanswered. Post a reply so they
		// are not left waiting: a plain-language failure message plus the
		// underlying error inside a collapsed <details> block, posted through the
		// same path as a normal answer so the thread is marked answered. A re-ask
		// — not a daemon retry — is the documented recovery for a failure reply,
		// so postChatReply's result is returned as-is: nil on a successful post
		// (the daemon treats the event as handled and does not retry), or a 5xx/
		// transport error when posting itself failed (the daemon retries the
		// whole turn).
		a.logf(ctx, "chat: resolving MR context failed: %v", err)
		return a.postChatReplyWithPolicy(ctx, client, project, mrID, opts.replyDiscussion, pending, botUserID, opts.replyRequested, opts.replyMuteEmoji, controls, chatFailureReplyBody(err))
	}
	toolRoot := opts.repoRoot
	if toolRoot == "" && profile.MaxToolCalls >= 0 {
		toolRoot = co.root
	}

	discussReq := review.DiscussRequest{
		ReviewCtx:                reviewCtx,
		Result:                   result,
		PinnedFindingID:          findingID,
		Messages:                 history,
		RepoRoot:                 toolRoot,
		Tools:                    chatToolset(toolRoot),
		DiffFormat:               profile.DiffFormat,
		DisableSuggestions:       profile.DisableSuggestions,
		DisableParallelToolCalls: a.disableParallelToolCalls,
		MaxToolCalls:             profile.MaxToolCalls,
		MaxDuplicateToolCalls:    profile.MaxDuplicateToolCalls,
		MaxOutputRetries:         profile.MaxOutputRetries,
		MaxReasoningSeconds:      profile.MaxReasoningSeconds,
	}
	update := gitLabChatUpdate{app: a, engine: engine, adapter: adapter, profile: profile, opts: opts,
		project: project, iid: mrID, botUserID: botUserID, pending: pending, controls: controls, request: discussReq, triggerNotes: notes}
	defer func() {
		if update.queuedRelease != nil {
			update.queuedRelease()
		}
	}()
	if execution != nil {
		return (&gitLabUpdateExecution{gitLabChatUpdate: &update, job: execution.job, store: execution.store}).executeJob(ctx)
	}
	discussReq.UpdateReview = update.discussionUpdateHandler()
	res, err := engine.Discuss(ctx, discussReq)
	if err != nil {
		if errors.Is(err, errChatReplySuperseded) {
			return nil
		}
		return fmt.Errorf("chat: discussion agent: %w", err)
	}
	reply := strings.TrimSpace(res.Reply)
	if reply == "" {
		// An empty completion means the model failed to answer, not that nothing
		// should be posted. Exiting successfully would let the daemon keep the
		// note's dedup mark and suppress redeliveries, leaving the question
		// permanently unanswered; a non-zero exit makes the handler forget the
		// note so a redelivery retries.
		return fmt.Errorf("chat: discussion agent returned an empty reply")
	}
	var markers []string
	if update.queuedJob != nil {
		markers = append(markers, reviewmd.UpdateJobReplyMarker(reviewmd.UpdateJobReply{JobID: update.queuedJob.ID, NoteID: pending, Phase: "scheduled"}))
	}
	postErr := a.postChatReplyWithPolicy(ctx, client, project, mrID, opts.replyDiscussion, pending, botUserID, opts.replyRequested, opts.replyMuteEmoji, controls, reply, markers...)
	if update.queuedJob != nil {
		// Also check after an uncertain POST: the reply may have landed. The
		// durable worker retries missing reactions before evaluating the job.
		if err := syncUpdateEyes(ctx, client, update.queuedJob, botUserID, true); err != nil {
			a.logf(ctx, "chat: update progress reaction awaits retry: %v", err)
		}
	}
	return postErr
}

type chatResponseClient interface {
	chatNoteClient
	MREmojis(ctx context.Context, project string, iid int) ([]glscm.AwardEmoji, error)
	NoteEmojis(ctx context.Context, project string, iid, noteID int) ([]glscm.AwardEmoji, error)
}

func gitLabThreadResponsesAllowed(ctx context.Context, client chatResponseClient, project string, mrID int, notes []glscm.DiscussionNote, botUserID int, muteEmoji string) (bool, error) {
	if len(notes) == 0 || reviewmd.ThreadCommandMuted(notes[0].Body) {
		return false, nil
	}
	if muteEmoji == "" {
		return true, nil
	}
	mrAwards, err := client.MREmojis(ctx, project, mrID)
	if err != nil {
		return false, err
	}
	if hasResponseMute(mrAwards, muteEmoji, botUserID) {
		return false, nil
	}
	noteAwards, err := client.NoteEmojis(ctx, project, mrID, notes[0].ID)
	if err != nil {
		return false, err
	}
	return !hasResponseMute(noteAwards, muteEmoji, botUserID), nil
}

func hasResponseMute(awards []glscm.AwardEmoji, name string, botUserID int) bool {
	for _, award := range awards {
		if award.Name == name && award.User.ID != botUserID {
			return true
		}
	}
	return false
}

// errChatReplySuperseded is internal to the reply path: a newer note (or the
// bot's own answer) arrived, so this turn quietly yields to the newer note's
// own handling instead of answering out of order.
var errChatReplySuperseded = errors.New("chat: reply superseded by a newer note")

// chatFreshTarget re-reads the thread and verifies that pending is still the
// note to answer under the target's CURRENT per-comment controls. It reports
// errChatReplySuperseded when a newer note arrived and errChatReplySuppressed
// when the live target no longer permits a reply.
func chatFreshTarget(ctx context.Context, client chatNoteClient, project string, mrID int, discussionID string, pending, botUserID int, requested bool, controls chatMessageControls) ([]glscm.DiscussionNote, error) {
	fresh, err := discussionWithFallbacks(ctx, client, project, mrID, discussionID, botUserID)
	if err != nil {
		return nil, fmt.Errorf("chat: rechecking response policy: %w", err)
	}
	if freshPending, stillOK := latestPendingNote(fresh, botUserID); !stillOK || freshPending != pending {
		return nil, errChatReplySuperseded
	}
	// Per-comment controls must honor edits made while the model was running.
	// An explicit request reaction or resume command overrides a skip phrase on
	// this same note, but never a mute command and never a target edited down to
	// controls only: there is no longer a question to answer.
	if !chatNoteDirectives(fresh, pending, controls).AllowsReply(requested) {
		return nil, errChatReplySuppressed
	}
	return fresh, nil
}

func (a *app) postChatReplyWithPolicy(ctx context.Context, client chatResponseClient, project string, mrID int, discussionID string, pending, botUserID int, requested bool, muteEmoji string, controls chatMessageControls, body string, markers ...string) error {
	fresh, err := chatFreshTarget(ctx, client, project, mrID, discussionID, pending, botUserID, requested, controls)
	if errors.Is(err, errChatReplySuperseded) {
		return nil
	}
	if err != nil {
		return err
	}
	allowed, err := gitLabThreadResponsesAllowed(ctx, client, project, mrID, fresh, botUserID, muteEmoji)
	if err != nil {
		return fmt.Errorf("chat: rechecking response policy: %w", err)
	}
	if !allowed {
		return errChatReplySuppressed
	}
	// The reaction lookups are extra round trips, and a question arriving during
	// them would leave the freshness result above stale. Answering anyway is the
	// more damaging failure: the newer question's own child would see this reply
	// as the latest note and drop it permanently. So re-verify ordering and the
	// target's controls LAST, immediately before the POST. Both reads are
	// non-atomic against the POST either way — GitLab offers no check-and-post —
	// and a mute landing in the remaining window only costs one extra reply.
	if muteEmoji != "" {
		if _, err := chatFreshTarget(ctx, client, project, mrID, discussionID, pending, botUserID, requested, controls); err != nil {
			if errors.Is(err, errChatReplySuperseded) {
				return nil
			}
			return err
		}
	}
	return a.postChatReplyUnchecked(ctx, client, project, mrID, discussionID, pending, body, markers...)
}

// chatNoteClient is the subset of the GitLab client the chat reply path uses:
// re-reading the thread (for fallback merging and the freshness recheck) and
// posting the reply (threaded, with a plain-note fallback). Narrowing to an
// interface lets the posting path be unit-tested without an HTTP server;
// *glscm.Client satisfies it.
type chatNoteClient interface {
	DiscussionNotes(ctx context.Context, project string, iid int, discussionID string) ([]glscm.DiscussionNote, error)
	MRNotes(ctx context.Context, project string, iid int) ([]glscm.MRNote, error)
	ReplyToMRDiscussionPath(ctx context.Context, project string, iid int, discussionID, body string) error
	CreateMRNotePath(ctx context.Context, project string, iid int, body string) error
}

// postChatReply posts body as the bot's answer to the pending note. It
// revalidates the thread first: if a newer user note has arrived (or the thread
// is otherwise no longer pending this note), it returns nil so the newer note's
// own handling proceeds — posting now would answer out of order and mark the
// newer question answered, permanently dropping it (a tiny window between this
// check and the POST remains; the SCM offers no atomic check-and-post).
// Otherwise it posts via the threaded-reply path, falling back to a plain MR
// note (carrying a hidden ChatReplyEnvelope) when GitLab rejects the threaded
// reply so the conversation state survives redeliveries. Sanitize defuses marker
// lookalikes and control characters; EscapeQuickActions defuses GitLab quick
// actions (/merge, /close, ...) — the reply is model-generated, and a commenter
// could prompt the model into emitting one, which the Notes API would execute
// under the BOT's identity and privileges. 5xx and transport errors stay fatal
// (returned) so the daemon retries the turn; nil means the reply was delivered
// or the note was deliberately not posted (superseded).
func (a *app) postChatReply(ctx context.Context, client chatNoteClient, project string, mrID int, discussionID string, pending, botUserID int, body string) error {
	fresh, err := discussionWithFallbacks(ctx, client, project, mrID, discussionID, botUserID)
	if err != nil {
		return fmt.Errorf("chat: rechecking thread before reply: %w", err)
	}
	if freshPending, stillOK := latestPendingNote(fresh, botUserID); !stillOK || freshPending != pending {
		return nil
	}
	return a.postChatReplyUnchecked(ctx, client, project, mrID, discussionID, pending, body)
}

// postChatReplyUnchecked performs the POST after its caller has completed all
// required freshness and policy reads.
func (a *app) postChatReplyUnchecked(ctx context.Context, client chatNoteClient, project string, mrID int, discussionID string, pending int, body string, markers ...string) error {
	var posted strings.Builder
	posted.WriteString(reviewmd.EscapeQuickActions(reviewmd.Sanitize(body)))
	for _, marker := range markers {
		posted.WriteString("\n\n")
		posted.WriteString(marker)
	}
	postedBody := posted.String()
	err := client.ReplyToMRDiscussionPath(ctx, project, mrID, discussionID, postedBody)
	if err == nil {
		return nil
	}
	var apiErr *glscm.APIError
	if !errors.As(err, &apiErr) || apiErr.Status >= 500 {
		return err
	}
	a.logf(ctx, "chat: threaded reply rejected (%v), posting as a plain MR note", err)
	noteBody := postedBody
	if marker := reviewmd.ChatReplyMarker(discussionID, pending); marker != "" {
		noteBody += "\n\n" + marker
	}
	return client.CreateMRNotePath(ctx, project, mrID, noteBody)
}

// chatFailureReplyBody builds a reply for the case where the chat could not
// produce an answer at all — currently when preparing the review context failed
// (a remote checkout that could not be cloned, or content filters/toolchain
// capture that could not read the MR). The author gets a plain-language apology
// and an invitation to re-ask, while the underlying error is preserved inside a
// collapsed <details> block so it is available for debugging without dominating
// the thread. The body is later passed through Sanitize and EscapeQuickActions
// by postChatReply, so the error text is inserted verbatim inside a fenced code
// block here.
func chatFailureReplyBody(err error) string {
	return "⚠️ I could not answer this question — preparing the review context failed. Please ask again in a new reply.\n\n" +
		"<details><summary>Error details</summary>\n\n```\n" + err.Error() + "\n```\n\n</details>"
}

// discussionWithFallbacks reads a discussion's notes and merges in the bot's
// fallback top-level answers — posted when GitLab rejected a threaded reply,
// each carrying a ChatReplyEnvelope bound to this discussion. Every fallback
// answer is inserted right after the note it answered, as a synthetic bot note,
// so pending-question detection and history conversion see the thread as if
// the reply had landed threaded.
func discussionWithFallbacks(ctx context.Context, client chatNoteClient, project string, mrID int, discussionID string, botUserID int) ([]glscm.DiscussionNote, error) {
	notes, err := client.DiscussionNotes(ctx, project, mrID, discussionID)
	if err != nil {
		return nil, err
	}
	if len(notes) == 0 {
		return notes, nil
	}
	mrNotes, err := client.MRNotes(ctx, project, mrID)
	if err != nil {
		return nil, fmt.Errorf("reading MR notes for fallback replies: %w", err)
	}
	return mergeFallbackReplies(notes, mrNotes, discussionID, botUserID), nil
}

// mergeFallbackReplies is the pure merge behind discussionWithFallbacks. Only
// notes authored by the bot itself are trusted as fallback answers (markers are
// encoded, not authenticated), and MRNotes returning the same note from both
// the notes and discussions endpoints is de-duplicated by source identity.
func mergeFallbackReplies(notes []glscm.DiscussionNote, mrNotes []glscm.MRNote, discussionID string, botUserID int) []glscm.DiscussionNote {
	replies := make(map[int][]glscm.DiscussionNote)
	dup := make(map[string]bool)
	for _, note := range mrNotes {
		if botUserID == 0 || note.AuthorID != botUserID {
			continue
		}
		for _, env := range reviewmd.CollectChatReplyEnvelopes(note.Body) {
			if env.DiscussionID != discussionID {
				continue
			}
			body := reviewmd.StripMarkers(note.Body)
			key := fmt.Sprintf("%d\x00%s", env.AnsweredNoteID, body)
			if note.ID > 0 {
				key = fmt.Sprintf("note:%d", note.ID)
			}
			if body == "" || dup[key] {
				continue
			}
			dup[key] = true
			replies[env.AnsweredNoteID] = append(replies[env.AnsweredNoteID], glscm.DiscussionNote{Body: body, AuthorID: botUserID, FallbackNoteID: note.ID, AnsweredNoteID: env.AnsweredNoteID})
		}
	}
	if len(replies) == 0 {
		return notes
	}
	merged := make([]glscm.DiscussionNote, 0, len(notes)+len(replies))
	for _, note := range notes {
		merged = append(merged, note)
		merged = append(merged, replies[note.ID]...)
	}
	return merged
}

// latestPendingNote returns the id of the thread's newest non-system note when
// that note is a user's — i.e. a question is pending an answer. ok=false when
// the newest activity is the bot's own reply (the pending question was already
// answered; answering again would duplicate) or the thread has no user notes.
func latestPendingNote(notes []glscm.DiscussionNote, botUserID int) (noteID int, ok bool) {
	answeredThrough := 0
	for _, note := range slices.Backward(notes) {
		if note.System {
			continue
		}
		if botUserID != 0 && note.AuthorID == botUserID {
			if reply := reviewmd.ReadUpdateJobReply(note.Body); reply.JobID != "" && reply.NoteID > 0 {
				answeredThrough = max(answeredThrough, reply.NoteID)
				continue
			}
			return 0, false
		}
		if note.ID <= answeredThrough {
			return 0, false
		}
		return note.ID, true
	}
	return 0, false
}

// findingExists reports whether the review contains a finding with the given id.
func findingExists(result *model.ReviewResult, findingID string) bool {
	if result == nil {
		return false
	}
	for _, f := range result.Findings {
		if f.ID == findingID {
			return true
		}
	}
	return false
}

// chatThreadToMessages maps a GitLab discussion's notes to conversation messages
// for the discussion agent. The root note (the finding or summary comment) is
// skipped — it is the review context, represented by the agent's own opener. The
// bot's own prior replies (author == botUserID) become assistant turns; everyone
// else's notes become user turns. System notes are dropped.
type chatMessageControls struct {
	keyword     string
	skipPhrases []string
}

func resolveChatMessageControls(controls []chatMessageControls) chatMessageControls {
	resolved := chatMessageControls{keyword: "nickpit"}
	if len(controls) == 0 {
		return resolved
	}
	if controls[0].keyword != "" {
		resolved.keyword = controls[0].keyword
	}
	resolved.skipPhrases = controls[0].skipPhrases
	return resolved
}

func stripChatMessageControls(body string, controls chatMessageControls) string {
	body = reviewmd.StripMarkers(body)
	return serve.ParseChatDirectives(body, controls.keyword, controls.skipPhrases).Remaining
}

func stripChatControlsFromReviewComments(reviewCtx *model.ReviewContext, controls chatMessageControls) {
	if reviewCtx == nil {
		return
	}
	comments := reviewCtx.Comments[:0]
	for _, comment := range reviewCtx.Comments {
		comment.Body = stripChatMessageControls(comment.Body, controls)
		if comment.Body != "" {
			comments = append(comments, comment)
		}
	}
	reviewCtx.Comments = comments
}

// chatNoteDirectives parses one note's LIVE controls. A note that has vanished
// yields the zero value, whose empty Remaining fails AllowsReply — the safe
// direction when the target can no longer be read.
func chatNoteDirectives(notes []glscm.DiscussionNote, noteID int, controls chatMessageControls) serve.ChatDirectives {
	for _, note := range notes {
		if note.ID == noteID {
			return serve.ParseChatDirectives(reviewmd.StripMarkers(note.Body), controls.keyword, controls.skipPhrases)
		}
	}
	return serve.ChatDirectives{}
}

func chatThreadToMessages(notes []glscm.DiscussionNote, botUserID int, controls ...chatMessageControls) []llm.Message {
	if len(notes) == 0 {
		return nil
	}
	return chatNotesToMessages(notes[1:], botUserID, controls...)
}

func chatNotesToMessages(notes []glscm.DiscussionNote, botUserID int, controls ...chatMessageControls) []llm.Message {
	resolvedControls := resolveChatMessageControls(controls)
	var msgs []llm.Message
	for _, note := range notes {
		if note.System {
			continue
		}
		body := stripChatMessageControls(note.Body, resolvedControls)
		if body == "" {
			continue
		}
		role := "user"
		if botUserID != 0 && note.AuthorID == botUserID {
			role = "assistant"
		}
		msgs = append(msgs, llm.Message{Role: role, Content: body})
	}
	return msgs
}

// persistChatSession saves a resumable chat session after a review, unless
// disabled with --no-session. It is best-effort and never fails the review.
// reviewCtx is the prepared context the pipeline actually reviewed; caching it
// gives an exact-context resume even when the diff is no longer reproducible
// (e.g. a local uncommitted review whose working tree moved on). headSHA records
// the remote head the context was built at, so a later chat can detect new
// commits and recreate the diff.
func (a *app) persistChatSession(ctx context.Context, profile config.Profile, req model.ReviewRequest, result *model.ReviewResult, reviewCtx *model.ReviewContext, headSHA string) string {
	if a.noSession || result == nil {
		return ""
	}
	// A finding-free review is saved too: "why did you find nothing here?" is a
	// legitimate follow-up, and the cached context makes it answerable without
	// re-fetching the diff.
	store, err := session.NewStore(a.sessionDir, session.WithMaxStored(profile.MaxSessions))
	if err != nil {
		a.warnf("chat: session store unavailable (review will not be resumable with `nickpit chat`): %v", err)
		return ""
	}
	sess := session.New()
	sess.ReviewID = result.ReviewID
	sess.Result = result
	sess.Model = result.Model
	sess.Profile = req.ProfileName
	if reviewCtx != nil {
		ctxCopy := *reviewCtx
		if req.Mode != model.ModeLocal {
			// The remote checkout is a temporary clone deleted right after this
			// call; do not leak its path into the cached context.
			ctxCopy.CheckoutRoot = ""
		}
		sess.Context = &ctxCopy
		// Record the exact diff identity the cache was built at — the context's
		// own SHAs when the source provided them (GitLab), else the checkout
		// head. Persisting BOTH keeps the first resume from treating a perfectly
		// fresh cache as stale (chatContext compares head and base).
		sess.ContextHeadSHA = firstNonEmpty(reviewCtx.DiffHeadSHA, headSHA)
		sess.ContextBaseSHA = reviewCtx.DiffBaseSHA
	}
	// Record the review's context-shaping options so a later refresh recreates
	// the same filtered context instead of whatever the then-current flags say.
	sess.ContextOptions = model.ContextOptionsFromRequest(req)
	// RepoRoot is persisted only for a local review: a remote review's RepoRoot is
	// a temporary clone deleted right after this call, so a resumed session must
	// not point retrieval tools at it. Source.BaseURL is the EFFECTIVE SCM API
	// host the review talked to (profile.GitLabBaseURL already carries any --url
	// or --gitlab-base-url override) — persisting it keeps a resumed chat in a
	// fresh process from falling back to the config host and sending the GitLab
	// token to the wrong server. It is never result.BaseURL, the LLM endpoint.
	repoRoot := ""
	if req.Mode == model.ModeLocal {
		repoRoot = req.RepoRoot
	}
	scmBaseURL := ""
	if f, ok := forges.All.Lookup(req.Mode); ok && f.ConfigurableBaseURL() {
		_, scmBaseURL = forges.Credentials(f, profile)
	}
	sess.Source = session.Source{
		Mode:       string(req.Mode),
		Submode:    req.Submode,
		Repo:       req.Repo,
		Identifier: req.Identifier,
		BaseRef:    req.BaseRef,
		HeadRef:    req.HeadRef,
		BaseURL:    scmBaseURL,
		RepoRoot:   repoRoot,
	}
	sess.Source = describeLocalSource(ctx, sess.Source)
	if err := store.Save(sess); err != nil {
		a.warnf("chat: could not save session (review will not be resumable with `nickpit chat`): %v", err)
		return ""
	}
	a.logf(ctx, "chat: session saved: id=%s", sess.ID)
	return sess.ID
}
