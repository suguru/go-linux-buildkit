package builder

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/suguru/go-linux-buildkit/internal/dockerfile"
	"github.com/suguru/go-linux-buildkit/internal/oci"
)

// External images are pinned to the first resolution for this build.
type sources struct {
	local    sourceTree
	stages   []*oci.Layout
	external map[string]sourceTree
	opt      Options
	temp     string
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
		tree = sourceTree{root: root, ignore: ignore}
	} else {
		layout, err := oci.New(filepath.Join(r.temp, fmt.Sprintf("source-%d", len(r.external))))
		if err != nil {
			return tree, err
		}
		if dir, ok := r.opt.Bases[ref]; ok {
			err = layout.Import(dir)
		} else if r.opt.Pull {
			err = layout.Pull(ctx, ref)
		} else {
			err = fmt.Errorf("unbound source %q", ref)
		}
		if err != nil {
			return tree, err
		}
		tree.stage = layout
	}
	r.external[ref] = tree
	return tree, nil
}

func (o Options) external(ref string) bool {
	_, base := o.Bases[ref]
	_, local := o.Contexts[ref]
	return base || local || o.Pull
}

// Re-parse each inherited trigger in the consuming stage. An imported
// config must not inject extra stages or register recursive triggers.
func (o Options) triggers(from dockerfile.Step, expressions []string) ([]dockerfile.Step, error) {
	var result []dockerfile.Step
	for _, expr := range expressions {
		steps, err := dockerfile.Plan([]byte("FROM scratch\n"+expr), dockerfile.Options{External: o.external})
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
