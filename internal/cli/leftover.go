package cli

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/moznion/go-sqletch/internal/codegen"
	"github.com/moznion/go-sqletch/internal/config"
	"github.com/moznion/go-sqletch/internal/diagnostics"
)

// maxProjectEntries bounds the files and directories the search for
// leftover packages looks at. A var for the tests.
var maxProjectEntries = 200_000

// leftoverPackages reports the generated files in directories that no target
// writes into any more (design 07 §2.1): a target was removed or moved, or
// matches no template. They compile on with the SQL of an earlier run, while
// staleGenerated and removeStaleGenerated see the directories of the current
// targets only. Nothing is deleted here; severity is what the finding is to
// the command.
//
// A directory belongs to a target of this run or to one of another sqletch
// config in the project, or in a directory above it (configsAbove). The
// other configs are read only when a file is in
// question. One that cannot be used ends the search with a warning, because
// the files could be its output.
func leftoverPackages(cfg config.Config, targets []config.ResolvedTarget, severity diagnostics.Severity) ([]diagnostics.Diagnostic, error) {
	root, err := os.OpenRoot(cfg.Dir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()

	skipped := func(file, why string) []diagnostics.Diagnostic {
		return []diagnostics.Diagnostic{diagnostics.Warnf(diagnostics.CodeGeneratedStale,
			diagnostics.Span{File: file},
			"generated packages that no target writes any more are not reported: %s", why)}
	}
	found, err := searchProject(root, cfg)
	if errors.Is(err, errProjectTooLarge) {
		return skipped(cfg.Path, err.Error()), nil
	}
	if err != nil {
		return nil, err
	}
	owned := outputDirInfos(cfg, targets)
	files := unowned(root, found.generated, owned)
	if len(files) == 0 {
		return nil, nil
	}
	for _, rel := range found.yaml {
		file := filepath.Join(cfg.Dir, filepath.FromSlash(rel))
		if file == filepath.Clean(cfg.Path) {
			continue
		}
		dirs, why := otherConfigDirs(root, rel, file)
		if why != "" {
			return skipped(file, fmt.Sprintf("some may be the output of %s, %s", rel, why)), nil
		}
		owned = append(owned, dirs...)
	}
	if files = unowned(root, files, owned); len(files) == 0 {
		return nil, nil
	}
	dirs, file, why, err := configsAbove(cfg.Dir)
	if err != nil {
		return nil, err
	}
	if why != "" {
		return skipped(file, fmt.Sprintf("some may be the output of %s, %s", file, why)), nil
	}
	owned = append(owned, dirs...)
	var diags []diagnostics.Diagnostic
	for _, rel := range unowned(root, files, owned) {
		d := diagnostics.Errorf(diagnostics.CodeGeneratedStale,
			diagnostics.Span{File: filepath.Join(cfg.Dir, filepath.FromSlash(rel))},
			"generated file %s is left over: no target of a sqletch config in this project writes into its directory any more, so its SQL no longer follows the templates, schema and policies", rel).
			WithHint("delete the generated files of this directory and use the package of a current target, or restore the target that wrote them; sqletch does not delete them")
		d.Severity = severity
		diags = append(diags, d)
	}
	return diags, nil
}

// configsAbove returns the output directories of the sqletch configs in the
// directories above dir, up to the root of the repository (the directory
// with .git; without one, the root of the filesystem). Only these
// directories themselves are looked at, not what else is below them. why is
// not empty when nobody can tell for the config file.
func configsAbove(dir string) (dirs []os.FileInfo, file, why string, err error) {
	dir, err = filepath.Abs(dir)
	if err != nil {
		return nil, "", "", err
	}
	for {
		if _, err := os.Lstat(filepath.Join(dir, ".git")); err == nil {
			return dirs, "", "", nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return dirs, "", "", nil
		}
		dir = parent
		found, file, why, err := configsIn(dir)
		if err != nil || why != "" {
			return nil, file, why, err
		}
		dirs = append(dirs, found...)
	}
}

// configsIn is configsAbove for the files of one directory. A file that
// cannot be read is passed over, unlike one inside the project: nothing says
// that it has to do with sqletch, and it must not end the search.
func configsIn(dir string) (dirs []os.FileInfo, file, why string, err error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if passOver(err) {
			err = nil
		}
		return nil, "", "", err
	}
	for _, e := range entries {
		file := filepath.Join(dir, e.Name())
		if !isYAMLName(e.Name()) || !isConfigFile(file) {
			continue
		}
		found, why := configDirs(file)
		if why != "" {
			return nil, file, why, nil
		}
		dirs = append(dirs, found...)
	}
	return dirs, "", "", nil
}

// isConfigFile reports whether file can be read and is a sqletch config.
func isConfigFile(file string) bool {
	if info, err := os.Stat(file); err != nil || !info.Mode().IsRegular() {
		return false
	}
	f, err := os.Open(file)
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()
	isConfig, err := config.IsConfig(f)
	return err == nil && isConfig
}

func isYAMLName(name string) bool {
	return strings.HasSuffix(name, ".yaml") || strings.HasSuffix(name, ".yml")
}

var errProjectTooLarge = errors.New("the project has too many files")

// projectFiles are the files of a project that the search needs, as
// slash-separated paths relative to it, in lexical order.
type projectFiles struct {
	generated []string // with sqletch's header
	yaml      []string
}

// searchProject walks the project. It follows no link to a directory, and
// root keeps it from reading anything outside. What it cannot read for lack
// of permission it passes over: the compiler cannot read it either.
func searchProject(root *os.Root, cfg config.Config) (projectFiles, error) {
	var found projectFiles
	cacheDir, cacheErr := os.Stat(cfg.Abs(cfg.Cache.Path))
	entries := 0
	err := fs.WalkDir(root.FS(), ".", func(rel string, d fs.DirEntry, err error) error {
		if err != nil {
			if rel != "." && passOver(err) {
				return nil
			}
			return err
		}
		if entries++; entries > maxProjectEntries {
			return fmt.Errorf("%w (more than %d)", errProjectTooLarge, maxProjectEntries)
		}
		name := d.Name()
		switch {
		case d.IsDir():
			if rel == "." {
				return nil
			}
			if !fs.ValidPath(rel) { // not UTF-8: root.FS cannot list it
				return fs.SkipDir
			}
			if strings.HasPrefix(name, ".") || name == "vendor" || name == "node_modules" || name == "testdata" ||
				hasFile(root, path.Join(rel, "go.mod")) || hasFile(root, path.Join(rel, "sqletch.yaml")) {
				return fs.SkipDir
			}
			if info, err := d.Info(); err == nil && cacheErr == nil && os.SameFile(info, cacheDir) {
				return fs.SkipDir
			}
		case strings.HasSuffix(name, ".gen.go"):
			if !d.Type().IsRegular() {
				return nil
			}
			generated, err := hasGeneratedHeader(root, rel)
			if err != nil && !passOver(err) {
				return err
			}
			if generated {
				found.generated = append(found.generated, rel)
			}
		case isYAMLName(name):
			found.yaml = append(found.yaml, rel)
		}
		return nil
	})
	return found, err
}

// passOver reports an error about a file that is not readable for this user,
// or that was removed during the walk.
func passOver(err error) bool {
	return errors.Is(err, fs.ErrPermission) || errors.Is(err, fs.ErrNotExist)
}

func hasFile(root *os.Root, rel string) bool {
	info, err := root.Stat(rel)
	return err == nil && !info.IsDir()
}

func hasGeneratedHeader(root *os.Root, rel string) (bool, error) {
	f, err := root.Open(rel)
	if err != nil {
		return false, err
	}
	defer func() { _ = f.Close() }()
	buf := make([]byte, len(codegen.Header)+1)
	n, err := io.ReadFull(f, buf)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return false, err
	}
	rest, ok := strings.CutPrefix(string(buf[:n]), codegen.Header)
	return ok && (rest == "\n" || rest == "\r"), nil
}

// outputDirInfos identifies the targets' output directories that exist. They
// are compared as the filesystem knows them, because a path can name one
// through a link or in another case.
func outputDirInfos(cfg config.Config, targets []config.ResolvedTarget) []os.FileInfo {
	var dirs []os.FileInfo
	for _, t := range targets {
		if info, err := os.Stat(t.Abs(cfg)); err == nil {
			dirs = append(dirs, info)
		}
	}
	return dirs
}

// unowned returns the files whose directory is none of dirs.
func unowned(root *os.Root, files []string, dirs []os.FileInfo) []string {
	var out []string
	dir, owned := "", false
	for _, f := range files {
		if d := path.Dir(f); d != dir {
			dir, owned = d, false
			if info, err := root.Stat(d); err == nil {
				for _, o := range dirs {
					owned = owned || os.SameFile(info, o)
				}
			}
		}
		if !owned {
			out = append(out, f)
		}
	}
	return out
}

// otherConfigDirs returns the output directories of the YAML file rel where
// it is a sqletch config. why is not empty when nobody can tell.
func otherConfigDirs(root *os.Root, rel, file string) (dirs []os.FileInfo, why string) {
	info, err := root.Stat(rel)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, "" // a dangling link
	}
	if err != nil {
		return nil, fmt.Sprintf("which cannot be read: %v", err)
	}
	if !info.Mode().IsRegular() {
		return nil, ""
	}
	f, err := root.Open(rel)
	if err != nil {
		return nil, fmt.Sprintf("which cannot be read: %v", err)
	}
	isConfig, err := config.IsConfig(f)
	_ = f.Close()
	if err != nil {
		return nil, fmt.Sprintf("which cannot be read: %v", err)
	}
	if !isConfig {
		return nil, ""
	}
	return configDirs(file)
}

// configDirs returns the output directories of the sqletch config file. why
// is not empty when the config cannot be used.
func configDirs(file string) (dirs []os.FileInfo, why string) {
	other, diags := config.Load(file)
	if !diagnostics.HasErrors(diags) {
		var res config.Resolution
		res, diags = other.ResolveTargets()
		if !diagnostics.HasErrors(diags) {
			return outputDirInfos(other, res.Targets), ""
		}
	}
	for _, d := range diags {
		if d.Severity == diagnostics.Error {
			// Not the message: it can quote a file that this config names,
			// and the user did not select this config.
			return nil, fmt.Sprintf("a sqletch config that cannot be used (%s); `sqletch check --config %s` shows why", d.Code, file)
		}
	}
	return nil, ""
}
