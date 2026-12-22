package clitest

import (
	"bytes"
	"context"
	"strings"

	"github.com/spf13/cobra"

	"github.com/zigai/naja"
)

// Result captures the exit code and separated standard output streams from a CLI invocation.
type Result struct {
	ExitCode int
	Stdout   string
	Stderr   string
}

// Run executes root with an empty standard input and returns the captured result.
func Run(ctx context.Context, root *cobra.Command, args ...string) Result {
	return RunWithStdin(ctx, root, "", args...)
}

// RunWithStdin executes root with the provided stdin string and returns the captured result.
func RunWithStdin(ctx context.Context, root *cobra.Command, stdin string, args ...string) Result {
	return RunWithOptions(ctx, root, stdin, args)
}

// RunWithOptions executes root with explicit stdin, args, and naja ExecOptions.
func RunWithOptions(
	ctx context.Context,
	root *cobra.Command,
	stdin string,
	args []string,
	opts ...naja.ExecOption,
) Result {
	var (
		stdout bytes.Buffer
		stderr bytes.Buffer
	)

	execOpts := make([]naja.ExecOption, 0, len(opts)+1)
	execOpts = append(execOpts, opts...)
	execOpts = append(execOpts, naja.WithArgs(args))

	code := naja.ExecuteWithIO(
		ctx,
		root,
		strings.NewReader(stdin),
		&stdout,
		&stderr,
		execOpts...,
	)

	return Result{
		ExitCode: code,
		Stdout:   stdout.String(),
		Stderr:   stderr.String(),
	}
}
