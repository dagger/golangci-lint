// Discover golangci-lint inputs from a local workspace snapshot.
package main

import (
	"bytes"
	"flag"
	"fmt"
	"go/parser"
	"go/scanner"
	"go/token"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"unicode"

	"golang.org/x/mod/modfile"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(cliArgs []string) error {
	flags := flag.NewFlagSet("go-includes", flag.ContinueOnError)
	root := flags.String("root", ".", "workspace root to scan")
	outputDir := flags.String("output-dir", "", "directory to write one file of include patterns per module to")
	if err := flags.Parse(cliArgs); err != nil {
		return err
	}
	if *outputDir == "" {
		return fmt.Errorf("--output-dir is required")
	}

	if flags.NArg() != 0 {
		return fmt.Errorf("unexpected arguments: %s", strings.Join(flags.Args(), " "))
	}

	index, err := indexLocal(*root)
	if err != nil {
		return err
	}
	return index.writeAllDir(*outputDir)
}

func moduleIncludeFile(moduleRoot string) string {
	return moduleFile(moduleRoot) + ".inc"
}

func moduleExcludeFile(moduleRoot string) string {
	return moduleFile(moduleRoot) + ".exc"
}

func moduleErrorFile(moduleRoot string) string {
	return moduleFile(moduleRoot) + ".err"
}

func moduleFile(moduleRoot string) string {
	if moduleRoot == "." {
		return "_root_"
	}
	return filepath.FromSlash(moduleRoot)
}

// writeAllDir writes each module's include patterns and, beside them, the
// patterns of the trees inside it that its lint doesn't read
// (moduleExcludeFile); or, for a module whose inputs can't be found, such as
// one with a file whose imports don't parse, why not (moduleErrorFile). Such a
// module is its own failure: the others are written as usual.
func (index *localIndex) writeAllDir(dir string) error {
	for _, moduleRoot := range index.moduleRoots {
		includes, excludes, err := index.inputsFor(moduleRoot)
		if err != nil {
			if err := writeModuleFile(dir, moduleErrorFile(moduleRoot), err.Error()); err != nil {
				return err
			}
			continue
		}
		if err := writeModuleFile(dir, moduleIncludeFile(moduleRoot), strings.Join(includes, "\n")+"\n"); err != nil {
			return err
		}
		if err := writeModuleFile(dir, moduleExcludeFile(moduleRoot), strings.Join(excludes, "\n")+"\n"); err != nil {
			return err
		}
	}
	return nil
}

func writeModuleFile(dir, name, data string) error {
	outPath := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(outPath), 0o755); err != nil {
		return err
	}
	return os.WriteFile(outPath, []byte(data), 0o644)
}

type localIndex struct {
	root            string
	moduleRoots     []string
	moduleSet       map[string]bool
	goFilesByModule map[string][]string
	// workDirs are the directories that hold a go.work.
	workDirs map[string]bool
	// embeds holds what each of those files embeds. A file is read once,
	// however many modules' closures hold it.
	embeds map[string]goFileEmbeds
}

// goFileEmbeds is a Go file's //go:embed directives, or why they can't be read.
type goFileEmbeds struct {
	directives []goDirective
	err        error
}

func indexLocal(root string) (*localIndex, error) {
	index := &localIndex{
		root:            root,
		moduleSet:       map[string]bool{},
		goFilesByModule: map[string][]string{},
		workDirs:        map[string]bool{},
	}
	var goMods, goFiles []string
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		switch {
		case d.Name() == "go.work":
			index.workDirs[path.Dir(rel)] = true
		case d.Name() == "go.mod":
			goMods = append(goMods, rel)
		case strings.HasSuffix(d.Name(), ".go"):
			goFiles = append(goFiles, rel)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	sort.Strings(goMods)
	for _, goModPath := range goMods {
		moduleRoot := strings.TrimSuffix(goModPath, "/go.mod")
		if goModPath == "go.mod" {
			moduleRoot = "."
		}
		index.moduleRoots = append(index.moduleRoots, moduleRoot)
		index.moduleSet[moduleRoot] = true
	}

	for _, goFile := range goFiles {
		moduleRoot, ok := containingModuleDir(index.moduleSet, path.Dir(goFile))
		if !ok {
			continue
		}
		index.goFilesByModule[moduleRoot] = append(index.goFilesByModule[moduleRoot], goFile)
	}
	index.readGoFiles()
	return index, nil
}

// readGoFiles reads the modules' Go files, as many at a time as Go runs.
func (index *localIndex) readGoFiles() {
	var files []string
	for _, moduleFiles := range index.goFilesByModule {
		sort.Strings(moduleFiles)
		files = append(files, moduleFiles...)
	}

	read := make([]goFileEmbeds, len(files))
	running := make(chan struct{}, runtime.GOMAXPROCS(0))
	var wg sync.WaitGroup
	for i, filePath := range files {
		running <- struct{}{}
		wg.Go(func() {
			defer func() { <-running }()
			data, err := os.ReadFile(filepath.Join(index.root, filepath.FromSlash(filePath)))
			if err != nil {
				read[i].err = err
				return
			}
			read[i].directives, read[i].err = goDirectivesInFile(filePath, data)
		})
	}
	wg.Wait()

	index.embeds = make(map[string]goFileEmbeds, len(files))
	for i, filePath := range files {
		index.embeds[filePath] = read[i]
	}
}

func (index *localIndex) includesFor(moduleRoot string) ([]string, error) {
	includes, _, err := index.inputsFor(moduleRoot)
	return includes, err
}

// inputsFor returns what linting the module reads: the patterns of the files
// to mount, and those of the trees inside them to leave out (see excludesFor).
func (index *localIndex) inputsFor(moduleRoot string) (includes, excludes []string, _ error) {
	queued := map[string]bool{moduleRoot: true}
	queue := []string{moduleRoot}

	for len(queue) > 0 {
		module := queue[0]
		queue = queue[1:]

		directives, err := index.directives(module)
		if err != nil {
			return nil, nil, err
		}

		includes = append(includes, includeBasePatterns(module)...)
		for _, directive := range directives {
			if !directive.isEmbed() {
				continue
			}
			patterns, err := directive.includePatterns()
			if err != nil {
				return nil, nil, err
			}
			includes = append(includes, patterns...)
		}

		next, err := index.replaceModules(module)
		if err != nil {
			return nil, nil, err
		}
		for _, nextModule := range next {
			if !queued[nextModule] {
				queued[nextModule] = true
				queue = append(queue, nextModule)
			}
		}
	}

	deduped := make([]string, 0, len(includes))
	seen := map[string]bool{}
	for _, include := range includes {
		if seen[include] {
			continue
		}
		seen[include] = true
		deduped = append(deduped, include)
	}
	// Go may load any module that a go.work at the module's root or above it
	// names. Rather than follow it, leave nothing out of such a module.
	if _, underWork := containingModuleDir(index.workDirs, moduleRoot); underWork {
		return deduped, nil, nil
	}
	return deduped, index.excludesFor(queued), nil
}

// excludesFor returns the pattern of each tree that linting a module reads
// nothing of: the outermost modules nested in one of the closure (the module and
// its local replacements) that are not themselves in it. The include patterns
// reach every Go file below a module's root, nested modules' too, so without
// this an edit to a module that is not linted changes what is. A nested module
// that holds one of the closure's is kept: leaving it out would take that one
// with it.
func (index *localIndex) excludesFor(closure map[string]bool) []string {
	under := func(root, of string) bool {
		return of == "." || strings.HasPrefix(root, of+"/")
	}
	var nested []string
	for _, root := range index.moduleRoots {
		if closure[root] {
			continue
		}
		inside, holds := false, false
		for member := range closure {
			if member != root && under(root, member) {
				inside = true
			}
			if member != root && under(member, root) {
				holds = true
			}
		}
		if inside && !holds {
			nested = append(nested, root)
		}
	}
	var excludes []string
	for _, root := range nested {
		outermost := true
		for _, other := range nested {
			if other != root && under(root, other) {
				outermost = false
			}
		}
		if outermost {
			excludes = append(excludes, path.Join(root, "**"))
		}
	}
	return excludes
}

func (index *localIndex) directives(moduleRoot string) ([]goDirective, error) {
	var directives []goDirective
	for _, filePath := range index.goFilesByModule[moduleRoot] {
		file := index.embeds[filePath]
		if file.err != nil {
			return nil, file.err
		}
		directives = append(directives, file.directives...)
	}
	return directives, nil
}

func (index *localIndex) replaceModules(moduleRoot string) ([]string, error) {
	goModPath := path.Join(moduleRoot, "go.mod")
	data, err := os.ReadFile(filepath.Join(index.root, filepath.FromSlash(goModPath)))
	if err != nil {
		return nil, err
	}
	goMod, err := modfile.Parse(goModPath, data, nil)
	if err != nil {
		return nil, err
	}

	var roots []string
	for _, replace := range goMod.Replace {
		if !isLocalReplace(replace) {
			continue
		}
		target := strings.TrimSuffix(replace.New.Path, "/")
		root := path.Join(path.Dir(goModPath), target)
		if !index.moduleSet[root] {
			return nil, fmt.Errorf("no Go module found for local replace target: %s", replace.New.Path)
		}
		roots = append(roots, root)
	}
	return roots, nil
}

func containingModuleDir(moduleSet map[string]bool, dir string) (string, bool) {
	dir = path.Clean(strings.TrimPrefix(dir, "/"))
	for {
		if moduleSet[dir] {
			return dir, true
		}
		if dir == "." {
			return "", false
		}
		dir = path.Dir(dir)
	}
}

func includeBasePatterns(moduleRoot string) []string {
	patterns := []string{
		"**/*.go",
		"**/*.c",
		"**/*.cc",
		"**/*.cpp",
		"**/*.cxx",
		"**/*.h",
		"**/*.hh",
		"**/*.hpp",
		"**/*.hxx",
		"**/*.s",
		"**/*.S",
		"**/*.syso",
		"go.mod",
		// excludesFor leaves out the nested modules the lint doesn't read. One
		// that stays, because it holds a module the lint reads, is mounted
		// whole, and Go finds its boundary in its go.mod.
		"**/go.mod",
		"go.sum",
		"**/go.sum",
		"go.work",
		"go.work.sum",
	}
	for i, pattern := range patterns {
		patterns[i] = path.Join(moduleRoot, pattern)
	}
	return patterns
}

func isLocalReplace(replace *modfile.Replace) bool {
	return replace.New.Version == "" && modfile.IsDirectoryPath(replace.New.Path)
}

// goDirectivesInFile returns a Go file's //go:embed directives. It reads the
// file as go/build does: parsed only up to the end of its imports, so a syntax
// error after them is the linter's to report, and only a file that mentions an
// embed is read further, for its comments.
func goDirectivesInFile(filePath string, data []byte) ([]goDirective, error) {
	fset := token.NewFileSet()
	if _, err := parser.ParseFile(fset, filePath, data, parser.ImportsOnly|parser.SkipObjectResolution); err != nil {
		return nil, err
	}
	if !bytes.Contains(data, []byte("//go:embed")) {
		return nil, nil
	}

	var comments scanner.Scanner
	comments.Init(fset.AddFile(filePath, -1, len(data)), data, nil, scanner.ScanComments)
	var directives []goDirective
	for {
		pos, tok, text := comments.Scan()
		if tok == token.EOF {
			return directives, nil
		}
		if tok != token.COMMENT {
			continue
		}
		directive := goDirective{
			filePath: filePath,
			position: fset.Position(pos).String(),
			comment:  text,
		}
		if directive.isEmbed() {
			directives = append(directives, directive)
		}
	}
}

type goDirective struct {
	filePath string
	position string
	comment  string
}

func (d goDirective) dir() string {
	dir := path.Dir(d.filePath)
	if dir == "." {
		return ""
	}
	return dir
}

func (d goDirective) isEmbed() bool {
	return d.hasName("go:embed")
}

func (d goDirective) args() ([]string, error) {
	name, argString, ok := d.line()
	if !ok {
		return nil, nil
	}

	var args []string
	for argString = strings.TrimLeftFunc(argString, unicode.IsSpace); argString != ""; argString = strings.TrimLeftFunc(argString, unicode.IsSpace) {
		switch argString[0] {
		case '`', '"':
			quoted, err := strconv.QuotedPrefix(argString)
			if err != nil {
				return nil, fmt.Errorf("%s: invalid quoted string in //%s: %s", d.position, name, argString)
			}
			arg, err := strconv.Unquote(quoted)
			if err != nil {
				return nil, fmt.Errorf("%s: invalid quoted string in //%s: %s", d.position, name, quoted)
			}
			args = append(args, arg)
			argString = argString[len(quoted):]
			if argString != "" && strings.TrimLeftFunc(argString, unicode.IsSpace) == argString {
				return nil, fmt.Errorf("%s: invalid quoted string in //%s: %s", d.position, name, argString)
			}
		default:
			i := strings.IndexFunc(argString, unicode.IsSpace)
			if i < 0 {
				i = len(argString)
			}
			args = append(args, argString[:i])
			argString = argString[i:]
		}
	}
	return args, nil
}

func (d goDirective) includePatterns() ([]string, error) {
	if d.isEmbed() {
		patterns, err := d.args()
		if err != nil {
			return nil, err
		}
		for i, pattern := range patterns {
			patterns[i] = strings.TrimPrefix(pattern, "all:")
		}
		return d.prefixed(patterns), nil
	}
	return nil, nil
}

func (d goDirective) prefixed(patterns []string) []string {
	for i, pattern := range patterns {
		if strings.HasPrefix(pattern, "/") {
			patterns[i] = strings.TrimPrefix(pattern, "/")
			continue
		}
		patterns[i] = path.Join(d.dir(), pattern)
	}
	return patterns
}

func (d goDirective) hasName(name string) bool {
	directiveName, _, ok := d.line()
	return ok && directiveName == name
}

func (d goDirective) line() (string, string, bool) {
	if !strings.HasPrefix(d.comment, "//") {
		return "", "", false
	}
	line := strings.TrimPrefix(d.comment, "//")
	nameEnd := strings.IndexFunc(line, unicode.IsSpace)
	if nameEnd < 0 {
		nameEnd = len(line)
	}
	name := line[:nameEnd]
	if name != "go:embed" {
		return "", "", false
	}
	return name, line[nameEnd:], true
}
