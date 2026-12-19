package builder

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/suguru/go-linux-buildkit/internal/dockerfile"
	"github.com/suguru/go-linux-buildkit/internal/oci"
)

// External images are pinned to the first resolution for this build.
type sources struct {
	indexFiles bool
	mu         sync.Mutex
	local      sourceTree
	stages     []*oci.Layout
	external   map[string]sourceTree
	images     map[string]*oci.Layout
	opt        Options
	temp       string
}

func (r *sources) close() {
	for _, tree := range r.external {
		if tree.root != nil {
			tree.root.Close()
		}
	}
}

func (r *sources) get(ctx context.Context, index int, ref string) (sourceTree, error) {
	if index >= 0 {
		return sourceTree{stage: r.stages[index]}, nil
	}
	if ref == "" {
		return r.local, nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if tree, ok := r.external[ref]; ok {
		return tree, nil
	}
	var tree sourceTree
	if dir, ok := r.opt.Contexts[ref]; ok {
		root, err := os.OpenRoot(dir)
		if err != nil {
			return tree, err
		}
		ignore, err := ignoredPaths(root)
		if err != nil {
			root.Close()
			return tree, err
		}
		tree = sourceTree{root: root, ignore: ignore, index: new(contextIndex)}
	} else {
		layout, err := r.image(ctx, ref)
		if err != nil {
			return tree, err
		}
		tree.stage = layout
	}
	r.external[ref] = tree
	return tree, nil
}

func (r *sources) image(ctx context.Context, ref string) (*oci.Layout, error) {
	if l := r.images[ref]; l != nil {
		return l, nil
	}
	layout, err := oci.NewWithContext(ctx, filepath.Join(r.temp, fmt.Sprintf("source-%d", len(r.images))))
	if err != nil {
		return nil, err
	}
	r.configureIndex(layout)
	if dir, ok := r.opt.Bases[ref]; ok {
		err = layout.Import(dir)
	} else if r.opt.Pull || r.opt.Offline {
		err = layout.Resolve(ctx, ref, r.opt.CacheDir, r.opt.Offline)
	} else {
		err = fmt.Errorf("unbound source %q", ref)
	}
	if err != nil {
		return nil, err
	}

	r.images[ref] = layout
	return layout, nil
}

func (o Options) external(ref string) bool {
	_, base := o.Bases[ref]
	_, local := o.Contexts[ref]
	return base || local || o.Pull || o.Offline
}

// Re-parse each inherited trigger in the consuming stage. An imported
// config must not inject extra stages or register recursive triggers.
func (o Options) triggers(from dockerfile.Step, expressions, prior []string) ([]dockerfile.Step, error) {
	var result []dockerfile.Step
	for _, expr := range expressions {
		steps, err := dockerfile.Plan([]byte("FROM scratch\n"+expr), dockerfile.Options{External: o.external, PriorStages: prior})
		if err != nil {
			return nil, err
		}
		if len(steps) != 2 || steps[1].Op == "FROM" || steps[1].Op == "MAINTAINER" || steps[1].Op == "ONBUILD" {
			return nil, fmt.Errorf("invalid ONBUILD trigger %q", expr)
		}
		s := steps[1]
		s.Stage, s.Line = from.Stage, from.Line
		result = append(result, s)
	}
	return result, nil
}

// A stage only passes on its own ONBUILD instructions. Expand them in the
// consuming namespace before marking dependencies, including mount sources.
func (r *sources) plan(ctx context.Context, steps []dockerfile.Step) ([][]dockerfile.Step, [][]int, error) {
	n := steps[len(steps)-1].Stage + 1
	groups := make([][]dockerfile.Step, n)
	triggers := make([][]string, n)
	names := make([]string, n)
	selected := n - 1
	if r.opt.Target != "" {
		selected = -1
	}
	for _, s := range steps {
		groups[s.Stage] = append(groups[s.Stage], s)
		if s.Op == "FROM" {
			names[s.Stage] = s.Name
			if r.opt.Target != "" && strings.EqualFold(r.opt.Target, s.Name) {
				selected = s.Stage
			}
		} else if s.Op == "ONBUILD" {
			triggers[s.Stage] = append(triggers[s.Stage], s.Args[0])
		}
	}
	if selected < 0 {
		return nil, nil, fmt.Errorf("unknown target stage %q", r.opt.Target)
	}
	needed := make([]bool, n)
	needed[selected] = true
	deps := make([][]int, n)
	for i := selected; i >= 0; i-- {
		if !needed[i] {
			groups[i] = nil
			continue
		}
		from := groups[i][0]
		var expr []string
		if from.Source >= 0 {
			expr = triggers[from.Source]
		} else if ref := from.Args[0]; ref != "scratch" {
			if _, ok := r.opt.Bases[ref]; !ok && !r.opt.Pull && !r.opt.Offline {
				return nil, nil, from.Error(fmt.Errorf("unbound base %q (use --base or --pull)", ref))
			}
			base, err := r.image(ctx, ref)
			if err != nil {
				return nil, nil, from.Error(err)
			}
			expr = base.OnBuild
		}
		if len(expr) > 0 {
			extra, err := r.opt.triggers(from, expr, names[:i])
			if err != nil {
				return nil, nil, from.Error(err)
			}
			groups[i] = slices.Insert(groups[i], 1, extra...)
		}

		mark := func(index int) {
			if index >= 0 && !slices.Contains(deps[i], index) {
				needed[index] = true
				deps[i] = append(deps[i], index)
			}
		}
		for _, s := range groups[i] {
			mark(s.Source)
			for _, idx := range s.Depends {
				mark(idx)
			}
		}
	}
	return groups[:selected+1], deps[:selected+1], nil
}

func (r *sources) configureIndex(l *oci.Layout) {
	l.IndexFiles = r.indexFiles
	if r.opt.CacheDir != "" && !r.opt.NoCache {
		l.SnapshotDir = filepath.Join(r.opt.CacheDir, "snapshots")
	}
}
