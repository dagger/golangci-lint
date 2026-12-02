// Discover golangci-lint inputs from a local workspace snapshot.
package main

import (
	"errors"
	"flag"
	"fmt"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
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
// one with a file that doesn't parse, why not (moduleErrorFile). Such a module
// is its own failure: the others are written as usual.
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
}

func indexLocal(root string) (*localIndex, error) {
	index := &localIndex{
		root:            root,
		moduleSet:       map[string]bool{},
		goFilesByModule: map[string][]string{},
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
	return index, nil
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
	workFollowed := false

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

		if len(queue) == 0 && !workFollowed {
			// With the replacements in, follow the go.work Go finds, and mount
			// that one only: a module it adds could carry a go.work of its own
			// that Go would find first.
			workFollowed = true
			workDir, members, err := index.nearestWorkModules(moduleRoot, queued)
			if err != nil {
				return nil, nil, err
			}
			if workDir != "" {
				includes = append(includes, path.Join(workDir, "go.work"), path.Join(workDir, "go.work.sum"))
			}
			for _, member := range members {
				if !queued[member] {
					queued[member] = true
					queue = append(queue, member)
				}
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
	return deduped, index.excludesFor(queued), nil
}

// excludesFor returns the pattern of each tree that linting a module reads
// nothing of: the outermost modules nested in one of the closure (the module,
// its local replacements, and the modules of the go.work Go finds from it) that
// are not themselves in it. The include patterns reach every Go file below a module's
// root, nested modules' too, so without this an edit to a module that is not
// linted changes what is. A nested module that holds one of the closure's is
// kept: leaving it out would take that one with it.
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
	files := index.goFilesByModule[moduleRoot]
	sort.Strings(files)

	var directives []goDirective
	for _, filePath := range files {
		data, err := os.ReadFile(filepath.Join(index.root, filepath.FromSlash(filePath)))
		if err != nil {
			return nil, err
		}
		fileDirectives, err := goDirectivesInFile(filePath, data)
		if err != nil {
			return nil, err
		}
		directives = append(directives, fileDirectives...)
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

// nearestWorkModules returns the directory of the go.work Go finds when it runs
// in the module's directory, and the roots of the modules it names. That is the
// nearest go.work at the module's root or above it, among the modules of the
// closure: the source mounts that one go.work and no other, so it is the only
// one Go can find. A go.work of a module the closure only depends on, below the
// module or beside it, is never read: Go does not. The directory is empty when
// there is none.
func (index *localIndex) nearestWorkModules(moduleRoot string, closure map[string]bool) (string, []string, error) {
	for dir := moduleRoot; ; dir = path.Dir(dir) {
		if closure[dir] {
			roots, found, err := index.workModules(dir)
			if err != nil {
				return "", nil, err
			}
			if found {
				return dir, roots, nil
			}
		}
		if dir == "." {
			return "", nil, nil
		}
	}
}

// workModules returns the roots of the modules the go.work at the root of a
// module names, if there is one: its use members and its local replacements.
// Go loads every one of them from the mounted source.
func (index *localIndex) workModules(moduleRoot string) (roots []string, found bool, _ error) {
	workPath := path.Join(moduleRoot, "go.work")
	data, err := os.ReadFile(filepath.Join(index.root, filepath.FromSlash(workPath)))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	work, err := modfile.ParseWork(workPath, data, nil)
	if err != nil {
		return nil, false, err
	}

	var targets []string
	for _, use := range work.Use {
		targets = append(targets, use.Path)
	}
	for _, replace := range work.Replace {
		if isLocalReplace(replace) {
			targets = append(targets, replace.New.Path)
		}
	}
	for _, target := range targets {
		root := path.Join(path.Dir(workPath), strings.TrimSuffix(target, "/"))
		if !index.moduleSet[root] {
			return nil, false, fmt.Errorf("no Go module found for go.work target: %s", target)
		}
		roots = append(roots, root)
	}
	return roots, true, nil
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
	}
	for i, pattern := range patterns {
		patterns[i] = path.Join(moduleRoot, pattern)
	}
	return patterns
}

func isLocalReplace(replace *modfile.Replace) bool {
	return replace.New.Version == "" && modfile.IsDirectoryPath(replace.New.Path)
}

func goDirectivesInFile(filePath string, data []byte) ([]goDirective, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, filePath, data, parser.ParseComments)
	if err != nil {
		return nil, err
	}

	var directives []goDirective
	for _, group := range file.Comments {
		for _, comment := range group.List {
			directive := goDirective{
				filePath: filePath,
				position: fset.Position(comment.Slash).String(),
				comment:  comment.Text,
			}
			if directive.isEmbed() {
				directives = append(directives, directive)
			}
		}
	}
	return directives, nil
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
