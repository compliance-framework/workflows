// Command policy-bundle packs a policy repo's policies into the archive that gooci uploads and the
// agent loads (internal/policybundle, docs/policy-bundle.md):
//
//	policy-bundle [--dir policies] [--opa opa] [--allow-no-policies] --output bundle.tar.gz
//
// It fails, and leaves no archive, if the directory has no policies, if the packed files aren't the
// directory's, or if `opa build` or `opa check` rejects them. With --allow-no-policies (CI), having no policies yet
// is a notice, not a failure; there is still no archive.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path"
	"strings"

	"github.com/compliance-framework/workflows/internal/policybundle"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if err := run(ctx, os.Args[1:], os.Stdout); err != nil {
		// A workflow command is one line; %0A is a newline in it.
		fmt.Fprintln(os.Stderr, "::error::"+strings.NewReplacer("%", "%25", "\r", "%0D", "\n", "%0A").Replace(err.Error()))
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("policy-bundle", flag.ContinueOnError)
	dir := fs.String("dir", policybundle.Folder, "directory holding the policies")
	opa := fs.String("opa", "opa", "opa binary that checks the bundle")
	allowNone := fs.Bool("allow-no-policies", false, "print a notice instead of failing when the directory has no policies yet")
	output := fs.String("output", "", "archive to write (required)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected arguments: %s", strings.Join(fs.Args(), " "))
	}
	if *output == "" {
		return errors.New("--output is required")
	}
	c, err := policybundle.Pack(ctx, *opa, *dir, *output)
	if *allowNone && errors.Is(err, policybundle.ErrNoPolicies) {
		fmt.Fprintf(stdout, "::notice::%s: no policies yet, nothing to pack\n", *dir)
		return nil
	}
	if err != nil {
		return err
	}
	// Quoted: a name with a newline could otherwise print a workflow command of its own.
	for _, p := range c.Paths() {
		fmt.Fprintf(stdout, "%q\n", path.Join(policybundle.Folder, p))
	}
	if len(c.LeftOut) > 0 {
		fmt.Fprintf(stdout, "Not policies or data, left out: %q\n", c.LeftOut)
	}
	policies, tests, data := c.Count()
	fmt.Fprintf(stdout, "Packed %s: %d policies, %d tests, %d data files.\n", *dir, policies, tests, data)
	return nil
}
