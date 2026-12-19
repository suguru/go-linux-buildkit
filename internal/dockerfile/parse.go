// Package dockerfile validates Dockerfiles and expands instructions in stage scope.
package dockerfile

import (
	"bytes"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/moby/buildkit/frontend/dockerfile/instructions"
	"github.com/moby/buildkit/frontend/dockerfile/linter"
	"github.com/moby/buildkit/frontend/dockerfile/parser"
	"github.com/moby/buildkit/frontend/dockerfile/shell"
	dockerspec "github.com/moby/docker-image-spec/specs-go/v1"
)

type Env map[string]string

func (e Env) Get(k string) (string, bool) { v, ok := e[k]; return v, ok }
func (e Env) Keys() []string              { return slices.Sorted(maps.Keys(e)) }
func (e Env) List() []string {
	var list []string
	for _, k := range e.Keys() {
		list = append(list, k+"="+e[k])
	}
	return list
}

type Step struct {
	Line                      int
	Op, Text                  string
	Args                      []string
	Stage                     int
	Name                      string
	Source                    int // Earlier stage for FROM or COPY, or -1.
	Chown, Chmod              string
	Inline                    []instructions.SourceContent
	Mounts                    []*instructions.Mount
	Health                    *dockerspec.HealthcheckConfig
	External, Network, Script string
	Depends                   map[string]int
	Exclude                   []string
	Parents, Link, KeepGit    bool
	Pivots                    []string
	Unpack                    *bool
	Checksum                  string
	cmd                       any
	escape                    rune
}

func (s Step) Error(err error) error { return fmt.Errorf("Dockerfile:%d: %s: %w", s.Line, s.Op, err) }

type Options struct {
	Overrides, Globals Env
	External           func(string) bool
	Warnings           io.Writer
	// Earlier stages visible to an inherited trigger.
	PriorStages []string
}

func Parse(data []byte) ([]Step, error) { return Plan(data, Options{}) }

var builtinSyntax = regexp.MustCompile(`^(docker\.io/)?docker/dockerfile:1(\.[0-9]+){0,2}(-labs)?$`)

// Plan resolves dependencies before stage-local variable expansion.
func Plan(data []byte, opt Options) ([]Step, error) {
	globals := opt.Globals
	if globals == nil {
		globals = Env{}
	}
	for _, prefix := range []string{"TARGET", "BUILD"} {
		for key, value := range map[string]string{"PLATFORM": "linux/arm64", "OS": "linux", "ARCH": "arm64", "VARIANT": "", "OSVERSION": ""} {
			globals[prefix+key] = value
		}
	}
	if syntax, _, _, ok := parser.DetectSyntax(data); ok && !builtinSyntax.MatchString(syntax) {
		return nil, fmt.Errorf("Dockerfile: unsupported frontend %q", syntax)
	}
	_, check, _, _ := parser.ParseDirective("check", data)
	config, err := linter.ParseLintOptions(check)
	if err != nil {
		return nil, fmt.Errorf("Dockerfile: %w", err)
	}
	config.Warn = func(rule, desc, url, msg string, loc []parser.Range) {
		if opt.Warnings != nil && len(loc) > 0 {
			fmt.Fprintln(opt.Warnings, linter.LintFormatShort(rule, msg, loc[0].Start.Line))
		}
	}
	lint := linter.New(config)
	r, err := parser.Parse(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("Dockerfile: %w", err)
	}
	var plan []Step
	stage := len(opt.PriorStages) - 1
	customShell := false
	names := map[string]int{}
	for i, name := range opt.PriorStages {
		if name != "" {
			names[name] = i
		}
	}
	lex := shell.NewLex(r.EscapeToken)
	for _, n := range r.AST.Children {
		s := Step{Line: n.StartLine, Op: strings.ToUpper(n.Value), Text: n.Original, Stage: stage, Source: -1, escape: r.EscapeToken}
		if stage < 0 && s.Op != "FROM" && s.Op != "ARG" {
			return nil, s.Error(fmt.Errorf("expected FROM at the start"))
		}
		if s.Op != "RUN" && s.Op != "COPY" && s.Op != "ADD" && s.Op != "FROM" && s.Op != "HEALTHCHECK" && len(n.Flags) > 0 {
			return nil, s.Error(fmt.Errorf("unsupported flags %v", n.Flags))
		}
		for _, flag := range n.Flags {
			if strings.HasSuffix(flag, "=") && strings.Count(flag, "=") == 1 {
				return nil, s.Error(fmt.Errorf("empty flag %s", flag))
			}
		}
		cmd, err := instructions.ParseInstructionWithLinter(n, lint)
		if err != nil {
			return nil, s.Error(err)
		}
		s.cmd = cmd
		switch s.Op {
		case "FROM":
			customShell = false
		case "SHELL":
			customShell = true
		case "CMD", "ENTRYPOINT":
			if !customShell && !n.Attributes["json"] {
				lint.Run(&linter.RuleJSONArgsRecommended, n.Location(), linter.RuleJSONArgsRecommended.Format(s.Op))
			}
		}
		switch c := cmd.(type) {
		case *instructions.ArgCommand:
			if stage < 0 {
				if err := s.Declare(globals, opt.Overrides, nil, globals); err != nil {
					return nil, s.Error(err)
				}
				continue
			}
		case *instructions.Stage:
			if c.Platform != "" {
				platform, _, err := lex.ProcessWord(c.Platform, globals)
				if err != nil {
					return nil, s.Error(err)
				}
				if platform != "linux/arm64" && platform != "linux/arm64/v8" {
					return nil, s.Error(fmt.Errorf("unsupported platform %q, expected linux/arm64", platform))
				}
			}
			base, _, err := lex.ProcessWord(c.BaseName, globals)
			if err != nil {
				return nil, s.Error(err)
			}
			if base == "" {
				return nil, s.Error(fmt.Errorf("empty base image"))
			}
			stage++
			s.Stage = stage
			s.Name = strings.ToLower(c.Name)
			if i, ok := names[strings.ToLower(base)]; ok {
				s.Source = i
			}
			if s.Name != "" {
				if _, exists := names[s.Name]; exists || s.Name == "scratch" {
					return nil, s.Error(fmt.Errorf("duplicate or reserved stage name %q", s.Name))
				}
				names[s.Name] = stage
			}
			s.Args = []string{base}
		case *instructions.CopyCommand:
			if c.From != "" {
				i, err := source(c.From, names, stage, opt)
				if err != nil {
					return nil, s.Error(err)
				}
				s.Source = i
				if i < 0 {
					s.External = c.From
				}
			}
			for _, src := range c.SourcePaths {
				if slices.Contains(strings.Split(src, "/"), "..") {
					return nil, s.Error(fmt.Errorf("invalid source %q", src))
				}
			}
		case *instructions.RunCommand:
			s.Network = instructions.GetNetwork(c)
			if instructions.GetSecurity(c) != "sandbox" {
				return nil, s.Error(fmt.Errorf("go-linux does not support insecure execution"))
			}
			if s.Network == "host" {
				return nil, s.Error(fmt.Errorf("go-linux cannot share the host network namespace"))
			}
			for _, dev := range instructions.GetDevices(c) {
				if dev.Required {
					return nil, s.Error(fmt.Errorf("required CDI device %q unavailable in go-linux", dev.Name))
				}
			}
			s.Depends = map[string]int{}
			for _, m := range instructions.GetMounts(c) {
				if m.From == "" {
					continue
				}
				i, err := source(m.From, names, stage, opt)
				if err != nil {
					return nil, s.Error(err)
				}
				s.Depends[m.From] = i
			}
		case *instructions.HealthCheckCommand:
			s.Health = c.Health
		case *instructions.MaintainerCommand:
			s.Args = []string{c.Maintainer}
		case *instructions.OnbuildCommand:
			s.Args = []string{c.Expression}
		case *instructions.AddCommand, *instructions.WorkdirCommand, *instructions.EnvCommand,
			*instructions.CmdCommand, *instructions.EntrypointCommand,
			*instructions.UserCommand, *instructions.LabelCommand, *instructions.ExposeCommand,
			*instructions.StopSignalCommand, *instructions.VolumeCommand, *instructions.ShellCommand:
		default:
			return nil, s.Error(fmt.Errorf("unsupported instruction"))
		}
		plan = append(plan, s)
	}
	if stage < len(opt.PriorStages) {
		return nil, fmt.Errorf("Dockerfile: missing FROM")
	}
	if err := lint.Error(); err != nil {
		return nil, fmt.Errorf("Dockerfile: %w", err)
	}
	return plan, nil
}

func source(ref string, names map[string]int, stage int, opt Options) (int, error) {
	i, ok := names[strings.ToLower(ref)]
	if !ok {
		var err error
		i, err = strconv.Atoi(ref)
		if err != nil {
			if opt.External != nil && opt.External(ref) {
				return -1, nil
			}
			return -1, fmt.Errorf("unbound source %q, expected an earlier stage or external source", ref)
		}
	}
	if i < 0 || i >= stage {
		return -1, fmt.Errorf("invalid stage reference %q", ref)
	}
	return i, nil
}

func (s Step) Declare(args, overrides, globals, env Env) error {
	lex := shell.NewLex(s.escape)
	for _, kv := range s.cmd.(*instructions.ArgCommand).Args {
		value, ok := overrides[kv.Key]
		if !ok && kv.Value != nil {
			var err error
			value, _, err = lex.ProcessWord(*kv.Value, env)
			if err != nil {
				return err
			}
			ok = true
		}
		if !ok {
			value, ok = args[kv.Key]
		}
		if !ok {
			value, ok = globals[kv.Key]
		}
		if ok {
			args[kv.Key] = value
		}
	}
	return nil
}

func (s *Step) Resolve(env Env, sh []string) error {
	lex := shell.NewLex(s.escape)
	expand := func(word string) (string, error) { v, _, err := lex.ProcessWord(word, env); return v, err }
	if c, ok := s.cmd.(instructions.SupportsSingleWordExpansion); ok {
		if err := c.Expand(expand); err != nil {
			return err
		}
	}
	if c, ok := s.cmd.(instructions.SupportsSingleWordExpansionRaw); ok {
		raw := shell.NewLex(s.escape)
		raw.SkipProcessQuotes = true
		if err := c.ExpandRaw(func(word string) (string, error) { v, _, err := raw.ProcessWord(word, env); return v, err }); err != nil {
			return err
		}
	}
	if len(sh) == 0 {
		sh = []string{"/bin/sh", "-c"}
	}
	command := func(c instructions.ShellDependantCmdLine) []string {
		if !c.PrependShell {
			return c.CmdLine
		}
		line := strings.Join(c.CmdLine, " ")
		if len(c.Files) == 1 && len(strings.Fields(line)) == 1 && parser.MustParseHeredoc(line) != nil {
			line = c.Files[0].Data
			if c.Files[0].Chomp {
				line = parser.ChompHeredocContent(line)
			}
			if strings.HasPrefix(line, "#!") {
				s.Script = line
				return []string{"/.go-linux-buildkit-script"}
			}
		} else {
			for _, file := range c.Files {
				line += "\n" + file.Data + file.Name
			}
		}
		return append(slices.Clone(sh), line)
	}
	switch c := s.cmd.(type) {
	case *instructions.HealthCheckCommand:
		return nil
	case *instructions.CopyCommand:
		s.Link, s.Parents, s.Exclude = c.Link, c.Parents, c.ExcludePatterns
		return s.sources(c.SourcesAndDest, c.Chown, c.Chmod)
	case *instructions.AddCommand:
		s.Link, s.Exclude, s.Checksum, s.Unpack = c.Link, c.ExcludePatterns, c.Checksum, c.Unpack
		s.KeepGit = c.KeepGitDir != nil && *c.KeepGitDir
		return s.sources(c.SourcesAndDest, c.Chown, c.Chmod)
	case *instructions.WorkdirCommand:
		s.Args = []string{c.Path}
	case *instructions.EnvCommand:
		for _, kv := range c.Env {
			s.Args = append(s.Args, kv.String())
		}
	case *instructions.LabelCommand:
		for _, kv := range c.Labels {
			s.Args = append(s.Args, kv.String())
		}
	case *instructions.UserCommand:
		s.Args = []string{c.User}
	case *instructions.StopSignalCommand:
		s.Args = []string{c.Signal}
	case *instructions.VolumeCommand:
		s.Args = c.Volumes
	case *instructions.ExposeCommand:
		for _, port := range c.Ports {
			words, err := lex.ProcessWords(port, env)
			if err != nil {
				return err
			}
			s.Args = append(s.Args, words...)
		}
	case *instructions.ShellCommand:
		s.Args = c.Shell
	case *instructions.RunCommand:
		s.Args = command(c.ShellDependantCmdLine)
		s.Mounts = instructions.GetMounts(c)
	case *instructions.CmdCommand:
		s.Args = command(c.ShellDependantCmdLine)
	case *instructions.EntrypointCommand:
		s.Args = command(c.ShellDependantCmdLine)
	}
	if len(s.Args) == 0 || s.Args[0] == "" {
		return fmt.Errorf("expected nonempty arguments")
	}
	return nil
}

func (s *Step) sources(c instructions.SourcesAndDest, chown, chmod string) error {
	s.Chown, s.Chmod = chown, chmod
	s.Inline = c.SourceContents
	for _, src := range c.SourcePaths {
		if s.Op == "ADD" && (strings.HasPrefix(src, "https://") || strings.HasPrefix(src, "http://") || strings.HasPrefix(src, "git://")) {
			s.Args = append(s.Args, src)
			continue
		}
		if s.Source >= 0 || s.External != "" {
			src = strings.TrimPrefix(src, "/")
			if src == "" {
				src = "."
			}
		}
		if src == "./" {
			src = "."
		}
		src = strings.TrimSuffix(strings.TrimPrefix(src, "./"), "/")
		if s.Parents {
			pivot := ""
			if before, after, ok := strings.Cut(src, "/./"); ok {
				if !fs.ValidPath(before) || !fs.ValidPath(after) {
					return fmt.Errorf("invalid pivot %q", src)
				}
				pivot = before + "/"
				src = path.Join(before, after)
			}
			s.Pivots = append(s.Pivots, pivot)
		}
		if !fs.ValidPath(src) || strings.Contains(src, "://") {
			return fmt.Errorf("invalid local source %q", src)
		}
		s.Args = append(s.Args, src)
	}
	if c.DestPath == "" || len(s.Args)+len(s.Inline) == 0 {
		return fmt.Errorf("missing source or destination")
	}
	s.Args = append(s.Args, c.DestPath)
	return nil
}
