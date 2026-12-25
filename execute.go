package naja

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/zigai/naja/term"
)

// Standard POSIX process exit codes and canonical JSON error codes.
const (
	ExitOK      = 0
	ExitError   = 1
	ExitUsage   = 2
	ExitSIGHUP  = 129
	ExitSIGINT  = 130
	ExitSIGPIPE = 141
	ExitSIGTERM = 143

	DefaultSIGINTGrace = 2 * time.Second

	CodeInvalidArgument   = "invalid_argument"
	CodeMissingSubcommand = "missing_subcommand"
	CodeInternalError     = "internal_error"

	ansiBoldRed = "\x1b[1;31m"
	ansiDim     = "\x1b[2m"
	ansiReset   = "\x1b[0m"
)

// SIGPIPEPolicy controls the exit status returned when execution terminates on a broken pipe.
type SIGPIPEPolicy int

const (
	// SIGPIPEExit141 exits with 141 on broken pipe (default).
	SIGPIPEExit141 SIGPIPEPolicy = iota
	// SIGPIPEExitZero exits with 0 on broken pipe.
	SIGPIPEExitZero
)

// ErrSubcommandRequired indicates that a command group was invoked without a subcommand.
var ErrSubcommandRequired = errors.New("subcommand required")

// UsageError represents a CLI parse or invocation error that exits with code 2.
//
//exhaustruct:optional
type UsageError struct {
	Err  error
	Code string
	Hint string
}

// DomainError represents a runtime/domain failure (exit 1) with an optional code and hint.
//
//exhaustruct:optional
type DomainError struct {
	Code string
	Err  error
	Hint string
}

// ExitCodeError carries an explicit process exit code and optional error message, code, and hint.
//
//exhaustruct:optional
type ExitCodeError struct {
	Code    int
	Err     error
	ErrCode string
	Hint    string
}

// ErrorInfo describes a command failure passed to a custom error formatter.
//
//exhaustruct:optional
type ErrorInfo struct {
	AppName  string
	Command  *cobra.Command
	Code     string
	Message  string
	Hint     string
	ExitCode int
	JSONMode bool
	Err      error
}

// ErrorFormatter formats a command error to w and reports whether it handled output.
type ErrorFormatter func(w io.Writer, info ErrorInfo) bool

// ErrorClassifier maps an application error to a classified ErrorInfo (for example custom exit
// codes, silent already-reported exits when Message == "", or doctor hints). Returning false falls
// back to naja's built-in classification.
type ErrorClassifier func(err error, cmd *cobra.Command) (ErrorInfo, bool)

// ExecOption configures Execute and ExecuteWithIO.
type ExecOption func(*execConfig)

//exhaustruct:optional
type execConfig struct {
	jsonMode        func(*cobra.Command) bool
	errorFormatter  ErrorFormatter
	errorClassifier ErrorClassifier
	cleanup         func()
	guard           *term.Guard
	args            []string
	hasArgs         bool
	sigpipePolicy   SIGPIPEPolicy
	shutdownGrace   time.Duration
	hasGrace        bool
	silentSignals   bool
	handleSIGHUP    bool
	sigtermExit143  bool
}

type jsonErrorEnvelope struct {
	Error jsonErrorDetail `json:"error"`
}

type jsonErrorDetail struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Hint    string `json:"hint,omitempty"`
}

type syncWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (s *syncWriter) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	n, err := s.w.Write(p)
	if err != nil {
		return n, fmt.Errorf("write stream: %w", err)
	}

	return n, nil
}

func (s *syncWriter) Flush() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if f, ok := s.w.(interface{ Flush() error }); ok {
		if err := f.Flush(); err != nil {
			return fmt.Errorf("flush stream: %w", err)
		}
	}

	return nil
}

func (s *syncWriter) Unwrap() io.Writer {
	return s.w
}

// Error returns the underlying usage error message.
func (e *UsageError) Error() string {
	if e == nil || e.Err == nil {
		return ""
	}

	return e.Err.Error()
}

// Unwrap returns the wrapped error.
func (e *UsageError) Unwrap() error {
	if e == nil {
		return nil
	}

	return e.Err
}

// Error returns the underlying domain error message.
func (e *DomainError) Error() string {
	if e == nil || e.Err == nil {
		return ""
	}

	return e.Err.Error()
}

// Unwrap returns the wrapped error.
func (e *DomainError) Unwrap() error {
	if e == nil {
		return nil
	}

	return e.Err
}

// Error returns the underlying error message, if any.
func (e *ExitCodeError) Error() string {
	if e == nil || e.Err == nil {
		return ""
	}

	return e.Err.Error()
}

// Unwrap returns the wrapped error.
func (e *ExitCodeError) Unwrap() error {
	if e == nil {
		return nil
	}

	return e.Err
}

// ExitErrorWithCode wraps err with an explicit exit code for Execute to return.
func ExitErrorWithCode(code int, err error) error {
	return &ExitCodeError{
		Code: code,
		Err:  err,
	}
}

// WithJSONMode overrides how Execute detects whether machine JSON error output is active.
func WithJSONMode(fn func(*cobra.Command) bool) ExecOption {
	return func(cfg *execConfig) {
		cfg.jsonMode = fn
	}
}

// WithErrorFormatter installs a custom error formatter for human or JSON error envelopes.
// Returning false falls back to naja's default rendering.
func WithErrorFormatter(fn ErrorFormatter) ExecOption {
	return func(cfg *execConfig) {
		cfg.errorFormatter = fn
	}
}

// WithErrorClassifier installs a custom classifier mapping domain/sentinel errors to exit codes,
// machine error codes, hints (such as "Run '<app> doctor' for details."), or silent exits.
func WithErrorClassifier(fn ErrorClassifier) ExecOption {
	return func(cfg *execConfig) {
		cfg.errorClassifier = fn
	}
}

// WithSilentSignals suppresses the stderr "^C Gracefully stopping..." notice on SIGINT (useful for
// TUIs, stdio wire protocols such as MCP, and daemons).
func WithSilentSignals() ExecOption {
	return func(cfg *execConfig) {
		cfg.silentSignals = true
	}
}

// WithSIGHUP enables SIGHUP interception alongside SIGINT and SIGTERM so TUIs and cleanup-heavy
// tools cancel cleanly when a controlling terminal disconnects.
func WithSIGHUP() ExecOption {
	return func(cfg *execConfig) {
		cfg.handleSIGHUP = true
	}
}

// WithSIGTERMExit143 forces commands that handle SIGTERM and return nil to exit 143 instead of 0.
func WithSIGTERMExit143() ExecOption {
	return func(cfg *execConfig) {
		cfg.sigtermExit143 = true
	}
}

// AllowCleanSignalExit keeps exit code 0 when cmd returns nil after SIGINT, SIGTERM, or SIGHUP, for
// daemons where a signal is the normal way to stop. It takes precedence over WithSIGTERMExit143.
func AllowCleanSignalExit(cmd *cobra.Command) {
	setAnnotation(cmd, cleanSignalExitAnnotationKey, "true")
}

// WithCleanup registers a callback run before ExecuteWithIO returns (including after panics),
// useful for restoring terminal cursor visibility or cooked mode.
func WithCleanup(fn func()) ExecOption {
	return func(cfg *execConfig) {
		cfg.cleanup = fn
	}
}

// WithGuard attaches a term.Guard restored on normal return, SIGINT, double Ctrl-C, SIGTERM,
// SIGPIPE, and panics.
func WithGuard(g *term.Guard) ExecOption {
	return func(cfg *execConfig) {
		cfg.guard = g
	}
}

// WithSIGPIPEPolicy configures exit status on broken pipe (default SIGPIPEExit141 -> 141;
// SIGPIPEExitZero -> 0).
func WithSIGPIPEPolicy(policy SIGPIPEPolicy) ExecOption {
	return func(cfg *execConfig) {
		cfg.sigpipePolicy = policy
	}
}

// WithShutdownGrace overrides the SIGINT graceful shutdown timeout (default 2s). Passing a
// negative duration disables the forced-exit timer while still exiting immediately on a second Ctrl-C.
func WithShutdownGrace(d time.Duration) ExecOption {
	return func(cfg *execConfig) {
		cfg.shutdownGrace = d
		cfg.hasGrace = true
	}
}

// WithArgs sets explicit command arguments before executing root. A nil slice is normalized to []string{}
// so Cobra never falls back to [os.Args][1:].
func WithArgs(args []string) ExecOption {
	return func(cfg *execConfig) {
		if args == nil {
			cfg.args = []string{}
		} else {
			cfg.args = args
		}

		cfg.hasArgs = true
	}
}

// IsBrokenPipe reports whether err represents a broken downstream pipe (EPIPE).
func IsBrokenPipe(err error) bool {
	return errors.Is(err, syscall.EPIPE)
}

// Execute runs root with OS standard streams and SIGINT/SIGTERM/SIGPIPE handling, returning a
// process exit code. The first SIGINT cancels ctx and prints a <= 2s grace notice on stderr (unless
// silent, JSON mode, or grace == 0); a second Ctrl-C or grace timeout restores terminal state and
// exits immediately.
func Execute(ctx context.Context, root *cobra.Command, opts ...ExecOption) int {
	var probeCfg execConfig

	for _, opt := range opts {
		if opt != nil {
			opt(&probeCfg)
		}
	}

	sigs := []os.Signal{os.Interrupt, syscall.SIGTERM}
	if probeCfg.handleSIGHUP {
		sigs = append(sigs, syscall.SIGHUP)
	}

	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, sigs...)

	defer signal.Stop(sigCh)

	return executeWithSignals(ctx, root, os.Stdin, os.Stdout, os.Stderr, sigCh, os.Exit, opts...)
}

type signalState struct {
	grace      time.Duration
	silent     bool
	syncErr    *syncWriter
	sigCh      chan os.Signal
	pipeCh     chan os.Signal
	execDone   chan struct{}
	done       chan struct{}
	cancel     context.CancelFunc
	cleanupAll func()
	exitFn     func(int)
	caught     atomic.Int32
	pipeCaught atomic.Bool
}

func executeWithSignals(
	ctx context.Context,
	root *cobra.Command,
	stdin io.Reader,
	stdout io.Writer,
	stderr io.Writer,
	sigCh chan os.Signal,
	exitFn func(int),
	opts ...ExecOption,
) int {
	var cfg execConfig

	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}

	grace := DefaultSIGINTGrace
	if cfg.hasGrace {
		grace = cfg.shutdownGrace
	}

	errTarget := stderr
	if errTarget == nil {
		errTarget = os.Stderr
	}

	syncErr := &syncWriter{mu: sync.Mutex{}, w: errTarget}

	var fallbackGuard *term.Guard
	if cfg.guard == nil {
		fallbackGuard = captureFallbackGuard(stdin, errTarget)
	}

	var cleanupOnce sync.Once

	cleanupAll := func() {
		cleanupOnce.Do(func() {
			if cfg.guard != nil {
				syncErr.mu.Lock()
				cfg.guard.Restore()
				syncErr.mu.Unlock()
			} else {
				fallbackGuard.Restore()
			}

			if cfg.cleanup != nil {
				cfg.cleanup()
			}
		})
	}

	pipeCh := make(chan os.Signal, 1)
	signal.Notify(pipeCh, syscall.SIGPIPE)

	sigCtx, cancel := context.WithCancel(ctx)

	silentSignals := cfg.silentSignals || isJSONMode(root, root, cfg)

	state := &signalState{
		grace:      grace,
		silent:     silentSignals,
		syncErr:    syncErr,
		sigCh:      sigCh,
		pipeCh:     pipeCh,
		execDone:   make(chan struct{}),
		done:       make(chan struct{}),
		cancel:     cancel,
		cleanupAll: cleanupAll,
		exitFn:     exitFn,
		caught:     atomic.Int32{},
		pipeCaught: atomic.Bool{},
	}

	go state.run()

	var stopOnce sync.Once

	stopSignals := func() {
		stopOnce.Do(func() {
			signal.Stop(pipeCh)

			if sigCh != nil {
				signal.Stop(sigCh)
			}

			cancel()
			close(state.execDone)
			<-state.done
			cleanupAll()
		})
	}
	defer stopSignals()

	runOpts := make([]ExecOption, 0, len(opts)+2)
	runOpts = append(runOpts, opts...)
	runOpts = append(runOpts, WithGuard(nil), WithCleanup(cleanupAll))

	cmd, code := executeWithIO(sigCtx, root, stdin, stdout, syncErr, runOpts...)

	stopSignals()

	return resolveSignalExitCode(cmd, code, state, cfg)
}

func resolveSignalExitCode(
	cmd *cobra.Command,
	code int,
	state *signalState,
	cfg execConfig,
) int {
	if state.pipeCaught.Load() {
		if cfg.sigpipePolicy == SIGPIPEExitZero {
			return ExitOK
		}

		return ExitSIGPIPE
	}

	sigCode := int(state.caught.Load())
	if sigCode == 0 {
		return code
	}

	if code == ExitOK && cmd != nil && cmd.Annotations[cleanSignalExitAnnotationKey] == "true" {
		return ExitOK
	}

	if sigCode == ExitSIGTERM {
		if code == ExitSIGINT || (code == ExitOK && cfg.sigtermExit143) {
			return ExitSIGTERM
		}

		return code
	}

	if code == ExitOK || code == ExitSIGINT {
		return sigCode
	}

	return code
}

func (s *signalState) run() {
	defer close(s.done)

	var (
		graceTimer *time.Timer
		graceC     <-chan time.Time
	)

	defer func() {
		if graceTimer != nil {
			graceTimer.Stop()
		}
	}()

	sigIntCount := 0

	for {
		select {
		case <-s.execDone:
			s.drainPipe()

			return
		case <-s.pipeCh:
			s.pipeCaught.Store(true)
			s.cancel()

			return
		case sig, ok := <-s.sigCh:
			if !ok {
				return
			}

			if s.handleSignal(sig, &sigIntCount, &graceTimer, &graceC) {
				return
			}
		case <-graceC:
			s.forceExit()

			return
		}
	}
}

func (s *signalState) handleSignal(
	sig os.Signal,
	sigIntCount *int,
	graceTimer **time.Timer,
	graceC *<-chan time.Time,
) bool {
	if sig == syscall.SIGTERM {
		s.handleTerminalSignal(ExitSIGTERM)
		return true
	}

	if sig == syscall.SIGHUP {
		s.handleTerminalSignal(ExitSIGHUP)
		return true
	}

	*sigIntCount++
	if *sigIntCount == 1 {
		*graceTimer = s.startSIGINTGrace()
		if *graceTimer != nil {
			*graceC = (*graceTimer).C
		}

		return false
	}

	s.forceExit()

	return true
}

func (s *signalState) drainPipe() {
	select {
	case <-s.pipeCh:
		s.pipeCaught.Store(true)
	default:
	}
}

func (s *signalState) handleTerminalSignal(exitCode int) {
	//nolint:gosec // exitCode is a POSIX exit code constant (0..255)
	s.caught.Store(int32(exitCode))

	// signal.Stop waits for the runtime's signal queue to drain, which would delay cancellation
	// past a stop that follows the signal.
	s.cancel()

	if s.sigCh != nil {
		signal.Stop(s.sigCh)
	}
}

func (s *signalState) startSIGINTGrace() *time.Timer {
	s.caught.Store(int32(ExitSIGINT))

	if !s.silent && s.grace > 0 {
		_, _ = io.WriteString(
			s.syncErr,
			"^C Gracefully stopping... (press Ctrl-C again to force exit)\n",
		)
		_ = s.syncErr.Flush()
	}

	s.cancel()

	if s.grace < 0 {
		return nil
	}

	return time.NewTimer(s.grace)
}

func (s *signalState) forceExit() {
	s.cleanupAll()

	if s.exitFn != nil {
		s.exitFn(ExitSIGINT)
	}
}

func captureFallbackGuard(stdin io.Reader, stderr io.Writer) *term.Guard {
	for _, candidate := range []any{stdin, stderr} {
		if guard := term.NewGuardFor(candidate, nil); guard.HasState() {
			return guard
		}
	}

	return nil
}

// ExecuteWithIO runs root with explicit I/O streams and maps errors to process exit codes.
func ExecuteWithIO(
	ctx context.Context,
	root *cobra.Command,
	stdin io.Reader,
	stdout io.Writer,
	stderr io.Writer,
	opts ...ExecOption,
) int {
	_, code := executeWithIO(ctx, root, stdin, stdout, stderr, opts...)

	return code
}

func executeWithIO(
	ctx context.Context,
	root *cobra.Command,
	stdin io.Reader,
	stdout io.Writer,
	stderr io.Writer,
	opts ...ExecOption,
) (*cobra.Command, int) {
	if root == nil {
		return nil, ExitError
	}

	var cfg execConfig

	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}

	if cfg.cleanup != nil {
		defer cfg.cleanup()
	}

	if cfg.guard != nil {
		defer cfg.guard.Restore()
	}

	if stdin != nil {
		root.SetIn(stdin)
	}

	if stdout != nil {
		root.SetOut(stdout)
	}

	if stderr != nil {
		root.SetErr(stderr)
	}

	if cfg.hasArgs {
		root.SetArgs(cfg.args)
	}

	if root.Annotations[appliedAnnotationKey] == "true" {
		ensureBuiltinsApplied(root, cfg)
	}

	restoreVersion := maybeApplyJSONVersionTemplate(root, cfg)
	defer restoreVersion()

	cmd, err := root.ExecuteContextC(ctx)
	if cmd == nil {
		cmd = root
	}

	if err == nil {
		return cmd, ExitOK
	}

	return cmd, handleExecutionError(ctx, root, cmd, err, cfg)
}

func ensureBuiltinsApplied(root *cobra.Command, cfg execConfig) {
	if !root.HasSubCommands() {
		return
	}

	args := cfg.args
	if !cfg.hasArgs {
		args = os.Args[1:]
	}

	if comp := findDirectSubcommand(root, "completion"); comp != nil {
		applyTree(comp)
	} else if !root.CompletionOptions.DisableDefaultCmd && len(args) > 0 && args[0] == "completion" {
		root.InitDefaultCompletionCmd()

		if comp := findDirectSubcommand(root, "completion"); comp != nil {
			applyTree(comp)
		}
	}

	if helpCmd := findDirectSubcommand(root, "help"); helpCmd != nil {
		applyTree(helpCmd)
	}
}

type messageError string

func (e messageError) Error() string { return string(e) }

func handleClassifiedError(
	errOut io.Writer,
	root *cobra.Command,
	failingCmd *cobra.Command,
	err error,
	jsonActive bool,
	cfg execConfig,
	classified ErrorInfo,
) int {
	if classified.AppName == "" {
		classified.AppName = root.DisplayName()
	}

	if classified.Command == nil {
		classified.Command = failingCmd
	}

	if classified.Err == nil {
		classified.Err = err
	}

	classified.JSONMode = jsonActive

	if classified.ExitCode == 0 {
		classified.ExitCode = ExitError
	}

	if classified.Message == "" {
		return classified.ExitCode
	}

	if classified.Code == "" {
		if classified.ExitCode == ExitUsage {
			classified.Code = CodeInvalidArgument
		} else {
			classified.Code = CodeInternalError
		}
	}

	if classified.ExitCode == ExitUsage {
		writeUsageError(
			errOut,
			classified.AppName,
			failingCmd,
			&UsageError{
				Err:  messageError(classified.Message),
				Code: classified.Code,
				Hint: classified.Hint,
			},
			jsonActive,
			cfg.errorFormatter,
		)

		return classified.ExitCode
	}

	writeDomainError(errOut, classified, cfg.errorFormatter)

	return classified.ExitCode
}

func handleExecutionError(
	ctx context.Context,
	root *cobra.Command,
	failingCmd *cobra.Command,
	err error,
	cfg execConfig,
) int {
	if IsBrokenPipe(err) {
		if cfg.sigpipePolicy == SIGPIPEExitZero {
			return ExitOK
		}

		return ExitSIGPIPE
	}

	if errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
		return ExitSIGINT
	}

	errOut := root.ErrOrStderr()
	jsonActive := isJSONMode(root, failingCmd, cfg)

	if cfg.errorClassifier != nil {
		if classified, ok := cfg.errorClassifier(err, failingCmd); ok {
			return handleClassifiedError(errOut, root, failingCmd, err, jsonActive, cfg, classified)
		}
	}

	if exitErr, ok := errors.AsType[*ExitCodeError](err); ok {
		if exitErr.Err != nil {
			errCode := exitErr.ErrCode
			if errCode == "" {
				errCode = CodeInternalError
			}

			info := ErrorInfo{
				AppName:  root.DisplayName(),
				Command:  failingCmd,
				Code:     errCode,
				Message:  exitErr.Err.Error(),
				Hint:     exitErr.Hint,
				ExitCode: exitErr.Code,
				JSONMode: jsonActive,
				Err:      exitErr.Err,
			}
			writeDomainError(errOut, info, cfg.errorFormatter)
		}

		return exitErr.Code
	}

	if errors.Is(err, ErrSubcommandRequired) {
		return handleSubcommandError(root, failingCmd, errOut, err, jsonActive, cfg.errorFormatter)
	}

	if usageErr, ok := asUsageError(err); ok {
		writeUsageError(
			errOut,
			root.DisplayName(),
			failingCmd,
			usageErr,
			jsonActive,
			cfg.errorFormatter,
		)

		return ExitUsage
	}

	code := CodeInternalError
	hint := ""
	msg := err.Error()

	if domErr, ok := errors.AsType[*DomainError](err); ok {
		if domErr.Code != "" {
			code = domErr.Code
		}

		hint = domErr.Hint
		msg = domErr.Error()
	}

	info := ErrorInfo{
		AppName:  root.DisplayName(),
		Command:  failingCmd,
		Code:     code,
		Message:  msg,
		Hint:     hint,
		ExitCode: ExitError,
		JSONMode: jsonActive,
		Err:      err,
	}
	writeDomainError(errOut, info, cfg.errorFormatter)

	return ExitError
}

func handleSubcommandError(
	root *cobra.Command,
	failingCmd *cobra.Command,
	errOut io.Writer,
	err error,
	jsonActive bool,
	formatter ErrorFormatter,
) int {
	if !jsonActive {
		_ = failingCmd.Help()

		return ExitUsage
	}

	hint := fmt.Sprintf("Run '%s --help' for details.", failingCmd.CommandPath())
	info := ErrorInfo{
		AppName:  root.DisplayName(),
		Command:  failingCmd,
		Code:     CodeMissingSubcommand,
		Message:  ErrSubcommandRequired.Error(),
		Hint:     hint,
		ExitCode: ExitUsage,
		JSONMode: true,
		Err:      err,
	}

	if formatter == nil || !formatter(errOut, info) {
		_ = writeJSONError(errOut, info.Code, info.Message, info.Hint)
	}

	return ExitUsage
}

func asUsageError(err error) (*UsageError, bool) {
	if usageErr, ok := errors.AsType[*UsageError](err); ok {
		return usageErr, true
	}

	if errors.Is(err, term.ErrNonInteractiveConfirm) ||
		errors.Is(err, term.ErrNonInteractiveEdit) {
		return &UsageError{Err: err}, true
	}

	if isCobraParseError(err) {
		return &UsageError{Err: err}, true
	}

	if ue, ok := err.(interface{ IsUsageError() bool }); ok && ue.IsUsageError() {
		return &UsageError{Err: err}, true
	}

	return nil, false
}

func isCobraParseError(err error) bool {
	msg := err.Error()
	prefixes := []string{
		"unknown command ",
		"unknown flag: ",
		"unknown shorthand flag: ",
		"flag needs an argument: ",
		"invalid argument ",
		"required flag(s) ",
		"if any flags in the group ",
		"at least one of the flags in the group ",
		"accepts ",
		"requires at least ",
	}

	for _, prefix := range prefixes {
		if strings.HasPrefix(msg, prefix) {
			return true
		}
	}

	return strings.Contains(msg, "cannot be used together")
}

func isJSONMode(root *cobra.Command, cmd *cobra.Command, cfg execConfig) bool {
	if cfg.jsonMode != nil {
		return cfg.jsonMode(cmd)
	}

	args := cfg.args
	if !cfg.hasArgs {
		args = os.Args[1:]
	}

	preCmd := resolveSubcommandForArgs(root, args)
	isRootTarget := (cmd == nil || cmd == root) && (preCmd == nil || preCmd == root)

	hasJSONFlag := definesFlag(cmd, "json") || definesFlag(preCmd, "json") ||
		definesRootFlag(root, "json", isRootTarget)
	hasFormatFlag := (definesFlag(cmd, "format") || definesFlag(preCmd, "format") ||
		definesRootFlag(root, "format", isRootTarget)) &&
		formatFlagAllowsJSON(root, cmd, preCmd, isRootTarget)

	if hasJSONFlag || hasFormatFlag {
		if active, seen := scanJSONOrFormatArg(
			root,
			preCmd,
			args,
			hasJSONFlag,
			hasFormatFlag,
		); seen {
			return active
		}
	}

	if flagBoolTrue(cmd, "json") || rootFlagBoolTrue(root, "json", isRootTarget) {
		return true
	}

	if hasFormatFlag && (flagFormatIsJSON(cmd) || rootFlagFormatIsJSON(root, isRootTarget)) {
		return true
	}

	return false
}

func formatFlagAllowsJSON(
	root *cobra.Command,
	cmd *cobra.Command,
	preCmd *cobra.Command,
	isRootTarget bool,
) bool {
	var f *pflag.Flag
	if f = lookupFlagAny(cmd, "format"); f == nil {
		f = lookupFlagAny(preCmd, "format")
	}

	if f == nil && root != nil {
		if isRootTarget {
			f = lookupFlagAny(root, "format")
		} else {
			f = root.PersistentFlags().Lookup("format")
		}
	}

	if f == nil {
		return false
	}

	choices := f.Annotations[flagChoicesAnnotationKey]
	if len(choices) == 0 {
		return true
	}

	for _, c := range choices {
		if strings.EqualFold(strings.TrimSpace(c), "json") {
			return true
		}
	}

	return false
}

func definesRootFlag(root *cobra.Command, name string, isRootTarget bool) bool {
	if root == nil {
		return false
	}

	if isRootTarget {
		return definesFlag(root, name)
	}

	return root.PersistentFlags().Lookup(name) != nil
}

func rootFlagBoolTrue(root *cobra.Command, name string, isRootTarget bool) bool {
	if root == nil {
		return false
	}

	if isRootTarget {
		return flagBoolTrue(root, name)
	}

	if root.PersistentFlags().Lookup(name) != nil {
		if val, err := root.PersistentFlags().GetBool(name); err == nil && val {
			return true
		}
	}

	return false
}

func rootFlagFormatIsJSON(root *cobra.Command, isRootTarget bool) bool {
	if root == nil {
		return false
	}

	if isRootTarget {
		return flagFormatIsJSON(root)
	}

	if f := root.PersistentFlags().Lookup("format"); f != nil && f.Value != nil {
		return strings.EqualFold(strings.TrimSpace(f.Value.String()), "json")
	}

	return false
}

func flagBoolTrue(cmd *cobra.Command, name string) bool {
	if cmd == nil {
		return false
	}

	for _, fs := range []*pflag.FlagSet{cmd.Flags(), cmd.PersistentFlags(), cmd.InheritedFlags()} {
		if fs.Lookup(name) != nil {
			if val, err := fs.GetBool(name); err == nil && val {
				return true
			}
		}
	}

	return false
}

func flagFormatIsJSON(cmd *cobra.Command) bool {
	if cmd == nil {
		return false
	}

	for _, fs := range []*pflag.FlagSet{cmd.Flags(), cmd.PersistentFlags(), cmd.InheritedFlags()} {
		if f := fs.Lookup("format"); f != nil && f.Value != nil {
			if strings.EqualFold(strings.TrimSpace(f.Value.String()), "json") {
				return true
			}
		}
	}

	return false
}

func definesFlag(cmd *cobra.Command, name string) bool {
	if cmd == nil {
		return false
	}

	return cmd.Flags().Lookup(name) != nil ||
		cmd.PersistentFlags().Lookup(name) != nil ||
		cmd.InheritedFlags().Lookup(name) != nil
}

func resolveSubcommandForArgs(root *cobra.Command, args []string) *cobra.Command {
	cur := root
	if cur == nil {
		return nil
	}

	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			break
		}

		if strings.HasPrefix(arg, "-") {
			if !strings.Contains(arg, "=") && flagTakesValue(cur, root, arg) {
				i++
			}

			continue
		}

		var matched *cobra.Command

		for _, sub := range cur.Commands() {
			if sub.Name() == arg || sub.HasAlias(arg) {
				matched = sub
				break
			}
		}

		if matched == nil {
			break
		}

		cur = matched
	}

	return cur
}

func flagTakesValue(cmd *cobra.Command, root *cobra.Command, arg string) bool {
	if name, ok := strings.CutPrefix(arg, "--"); ok {
		flag := lookupFlagAny(cmd, name)
		if flag == nil {
			flag = lookupFlagAny(root, name)
		}

		return flag != nil && flag.NoOptDefVal == ""
	}

	if len(arg) >= 2 && arg[0] == '-' {
		shorts := arg[1:]
		for idx := 0; idx < len(shorts); idx++ {
			short := shorts[idx : idx+1]

			flag := lookupShorthandAny(cmd, short)
			if flag == nil {
				flag = lookupShorthandAny(root, short)
			}

			if flag == nil {
				return false
			}

			if flag.NoOptDefVal == "" {
				// If more characters follow in this token (e.g. -fval), the value is inline.
				return idx == len(shorts)-1
			}
		}
	}

	return false
}

func lookupFlagAny(cmd *cobra.Command, name string) *pflag.Flag {
	if cmd == nil {
		return nil
	}

	for _, fs := range []*pflag.FlagSet{cmd.Flags(), cmd.PersistentFlags(), cmd.InheritedFlags()} {
		if f := fs.Lookup(name); f != nil {
			return f
		}
	}

	return nil
}

func lookupShorthandAny(cmd *cobra.Command, short string) *pflag.Flag {
	if cmd == nil {
		return nil
	}

	for _, fs := range []*pflag.FlagSet{cmd.Flags(), cmd.PersistentFlags(), cmd.InheritedFlags()} {
		if f := fs.ShorthandLookup(short); f != nil {
			return f
		}
	}

	return nil
}

func scanJSONOrFormatArg(
	root *cobra.Command,
	targetCmd *cobra.Command,
	args []string,
	hasJSONFlag bool,
	hasFormatFlag bool,
) (bool, bool) {
	active := false
	seen := false

	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			break
		}

		if hasJSONFlag {
			if val, ok := parseJSONArg(arg); ok {
				active = val
				seen = true

				continue
			}
		}

		if hasFormatFlag {
			if val, ok := strings.CutPrefix(arg, "--format="); ok {
				active = strings.EqualFold(strings.TrimSpace(val), "json")
				seen = true

				continue
			}

			if arg == "--format" && i+1 < len(args) && args[i+1] != "--" {
				active = strings.EqualFold(strings.TrimSpace(args[i+1]), "json")
				seen = true
				i++

				continue
			}
		}

		if strings.HasPrefix(arg, "-") && !strings.Contains(arg, "=") &&
			flagTakesValue(targetCmd, root, arg) {
			i++
		}
	}

	return active, seen
}

func parseJSONArg(arg string) (bool, bool) {
	if arg == "--json" {
		return true, true
	}

	val, ok := strings.CutPrefix(arg, "--json=")
	if !ok {
		return false, false
	}

	parsed, err := strconv.ParseBool(val)

	return parsed, err == nil
}

func formatUsageLine(cmd *cobra.Command) string {
	isGroup := cmd.Annotations[groupAnnotationKey] == "true" || isRequireSubcommand(cmd.RunE)
	if isGroup && cmd.HasAvailableSubCommands() && !strings.Contains(cmd.Use, " ") {
		return cmd.CommandPath() + " <command> [flags]"
	}

	return cmd.UseLine()
}

func writeUsageError(
	w io.Writer,
	appName string,
	cmd *cobra.Command,
	usageErr *UsageError,
	jsonActive bool,
	formatter ErrorFormatter,
) {
	hint := usageErr.Hint
	if hint == "" {
		hint = fmt.Sprintf("Run '%s --help' for details.", cmd.CommandPath())
	}

	code := usageErr.Code
	if code == "" {
		code = CodeInvalidArgument
	}

	info := ErrorInfo{
		AppName:  appName,
		Command:  cmd,
		Code:     code,
		Message:  usageErr.Error(),
		Hint:     hint,
		ExitCode: ExitUsage,
		JSONMode: jsonActive,
		Err:      usageErr,
	}

	if formatter != nil && formatter(w, info) {
		return
	}

	if jsonActive {
		_ = writeJSONError(w, info.Code, info.Message, info.Hint)
		return
	}

	prefix := formatErrorPrefix(w, appName)
	hintOut := formatErrorHint(w, hint)
	_, _ = fmt.Fprintf(
		w,
		"%s %s\n\nUsage: %s\n\n%s\n",
		prefix,
		info.Message,
		formatUsageLine(cmd),
		hintOut,
	)
}

func writeDomainError(w io.Writer, info ErrorInfo, formatter ErrorFormatter) {
	if formatter != nil && formatter(w, info) {
		return
	}

	if info.JSONMode {
		_ = writeJSONError(w, info.Code, info.Message, info.Hint)
		return
	}

	prefix := formatErrorPrefix(w, info.AppName)
	if info.Hint != "" {
		hintOut := formatErrorHint(w, info.Hint)
		_, _ = fmt.Fprintf(w, "%s %s\n%s\n", prefix, info.Message, hintOut)

		return
	}

	_, _ = fmt.Fprintf(w, "%s %s\n", prefix, info.Message)
}

func formatErrorPrefix(w io.Writer, appName string) string {
	if term.ColorEnabled(w) {
		return ansiBoldRed + appName + ":" + ansiReset
	}

	return appName + ":"
}

func formatErrorHint(w io.Writer, hint string) string {
	if term.ColorEnabled(w) {
		return ansiDim + hint + ansiReset
	}

	return hint
}

func writeJSONError(w io.Writer, code string, message string, hint string) error {
	if err := term.WriteJSON(w, jsonErrorEnvelope{
		Error: jsonErrorDetail{
			Code:    code,
			Message: message,
			Hint:    hint,
		},
	}); err != nil {
		return fmt.Errorf("write json error: %w", err)
	}

	return nil
}
