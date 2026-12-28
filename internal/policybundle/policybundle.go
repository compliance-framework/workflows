// Package policybundle packs a policy repo's policies into the archive that gooci uploads and the
// agent loads.
//
// The archive holds one folder, policies/, which is what the agent opens in the image it
// downloads. The folder is a copy of the repo's policy directory: every .rego file, tests
// included, and every data file at the path it has there. The archive isn't what `opa build`
// writes: where that puts the policies depends on the OPA version (1.23.0 dropped the folder), and
// every version moves the data files to the archive's root, where the agent doesn't look. `opa
// build` still runs, on the packed folder, as the check that it compiles.
package policybundle

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
)

// Folder is the folder of the image that the agent opens, whatever the directory is called in the
// repo.
const Folder = "policies"

// ErrNoPolicies is what Pack returns for a directory with no policies, if nothing else is wrong
// with it. An agent has nothing to evaluate in such a bundle.
var ErrNoPolicies = errors.New("no policies (.rego files other than _test.rego)")

// Contents are the files of a policy bundle by slash-separated path relative to the policy
// directory.
type Contents struct {
	Files map[string][]byte
	// LeftOut are the directory's other files.
	LeftOut []string
}

// Paths returns the paths of the files, sorted.
func (c Contents) Paths() []string {
	return slices.Sorted(maps.Keys(c.Files))
}

// Count returns the number of policies (.rego files that aren't tests), tests and data files.
func (c Contents) Count() (policies, tests, data int) {
	for p := range c.Files {
		switch {
		case strings.HasSuffix(p, "_test.rego"):
			tests++
		case strings.HasSuffix(p, ".rego"):
			policies++
		case isData(p):
			data++
		}
	}
	return policies, tests, data
}

// isData reports whether OPA loads the file as data (at the path of its directory).
func isData(p string) bool {
	switch path.Base(p) {
	case "data.json", "data.yaml", "data.yml":
		return true
	}
	return false
}

// isPacked reports whether the file belongs in the bundle. OPA's own .manifest doesn't: no image
// had one in Folder, OPA versions disagree on what one in a subfolder means, and one that names
// roots makes the agent fail to add an operator's policy_data.
func isPacked(p string) bool {
	return strings.HasSuffix(p, ".rego") || isData(p)
}

// Read reads the bundle files in the policy directory dir.
func Read(dir string) (Contents, error) {
	dir = filepath.Clean(dir)
	info, err := os.Lstat(dir)
	if err != nil {
		return Contents{}, err
	}
	if !info.IsDir() {
		// `opa build` finds nothing behind a link, and doesn't say so.
		return Contents{}, fmt.Errorf("%s is not a directory (a link to one doesn't count)", dir)
	}
	c := Contents{Files: map[string][]byte{}}
	err = filepath.WalkDir(dir, func(file string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, err := filepath.Rel(dir, file)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if !d.Type().IsRegular() {
			// OPA skips links, so what they stand for would be missing without a word.
			target, err := os.Stat(file)
			if isPacked(rel) || (err == nil && target.IsDir()) {
				return fmt.Errorf("%s is a link or special file, which OPA doesn't read: put the file itself there", file)
			}
			c.LeftOut = append(c.LeftOut, rel)
			return nil
		}
		if !isPacked(rel) {
			c.LeftOut = append(c.LeftOut, rel)
			return nil
		}
		c.Files[rel], err = os.ReadFile(file)
		return err
	})
	return c, err
}

// Write writes the archive, a gzipped tar of Folder. The same files always give the same bytes:
// they are sorted, and have no times or owners.
func Write(w io.Writer, c Contents) error {
	gz := gzip.NewWriter(w)
	tw := tar.NewWriter(gz)
	for _, p := range c.Paths() {
		b := c.Files[p]
		if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: path.Join(Folder, p), Mode: 0o644, Size: int64(len(b))}); err != nil {
			return err
		}
		if _, err := tw.Write(b); err != nil {
			return err
		}
	}
	return errors.Join(tw.Close(), gz.Close())
}

// Check compares the archive at file with the policy directory it was packed from: Folder must
// hold the directory's bundle files, byte for byte, and the archive nothing else. A data file is
// missing only if the directory has it.
func Check(file string, want Contents) error {
	got, err := readArchive(file)
	if err != nil {
		return fmt.Errorf("%s: %w", file, err)
	}
	var problems []error
	inFolder := false
	for _, name := range slices.Sorted(maps.Keys(got)) {
		rel, ok := strings.CutPrefix(name, Folder+"/")
		inFolder = inFolder || ok
		if _, known := want.Files[rel]; !ok || !known {
			problems = append(problems, fmt.Errorf("%s is in the bundle, but not in the policy directory", name))
		}
	}
	if !inFolder {
		problems = append(problems, fmt.Errorf("the bundle has no %s/ folder, which the agent loads", Folder))
	}
	for _, p := range want.Paths() {
		name := path.Join(Folder, p)
		if b, ok := got[name]; !ok {
			problems = append(problems, fmt.Errorf("%s is missing from the bundle", name))
		} else if !bytes.Equal(b, want.Files[p]) {
			problems = append(problems, fmt.Errorf("%s in the bundle differs from the policy directory's", name))
		}
	}
	return errors.Join(problems...)
}

// readArchive returns the files of a gzipped tar by name.
func readArchive(file string) (map[string][]byte, error) {
	f, err := os.Open(file)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return nil, err
	}
	files := map[string][]byte{}
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return files, nil
		}
		if err != nil {
			return nil, err
		}
		if h.Typeflag != tar.TypeReg || !filepath.IsLocal(h.Name) {
			return nil, fmt.Errorf("unexpected entry %q", h.Name)
		}
		if files[h.Name], err = io.ReadAll(tr); err != nil {
			return nil, err
		}
	}
}

// unpack writes the files of a gzipped tar to dir.
func unpack(archive, dir string) error {
	files, err := readArchive(archive)
	if err != nil {
		return err
	}
	for name, b := range files {
		file := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(file, b, 0o644); err != nil {
			return err
		}
	}
	return nil
}

// Pack packs the policy directory dir into the archive output, then checks the archive: its files
// against dir (Check), and that the opa binary accepts the folder in it. A directory without data
// files is normal; one without policies ends in ErrNoPolicies. On an error there is no output file.
func Pack(ctx context.Context, opa, dir, output string) (c Contents, err error) {
	if c, err = Read(dir); err != nil {
		return c, err
	}
	noPolicies := fmt.Errorf("%s has %w", dir, ErrNoPolicies)
	if len(c.Files) == 0 {
		return c, noPolicies
	}
	var b bytes.Buffer
	if err := Write(&b, c); err != nil {
		return c, err
	}
	if err := os.WriteFile(output, b.Bytes(), 0o644); err != nil {
		return c, err
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, os.Remove(output))
		}
	}()
	// From the directory again, not from what was packed.
	want, err := Read(dir)
	if err != nil {
		return c, err
	}
	if err := Check(output, want); err != nil {
		return c, err
	}
	if err := compile(ctx, opa, output); err != nil {
		return c, err
	}
	if policies, _, _ := c.Count(); policies == 0 {
		return c, noPolicies
	}
	return c, nil
}

// compile runs `opa build` and `opa check` on the archive's folder, as the agent gets it. `opa
// check` also finds a data file that sets what a policy defines, which `opa build` lets through and
// the agent stops at. Only the exit status counts: what `opa build` writes is thrown away.
func compile(ctx context.Context, opa, archive string) error {
	dir, err := os.MkdirTemp("", "policy-bundle-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	if err := unpack(archive, dir); err != nil {
		return err
	}
	if opa, err = exec.LookPath(opa); err != nil {
		return err
	}
	if opa, err = filepath.Abs(opa); err != nil {
		return err
	}
	for _, args := range [][]string{
		{"build", "--bundle", Folder, "--output", filepath.Join(dir, "opa-build.tar.gz")},
		{"check", "--bundle", Folder},
	} {
		cmd := exec.CommandContext(ctx, opa, args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("opa %s: %w\n%s", args[0], err, bytes.TrimSpace(out))
		}
	}
	return nil
}
