package list

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/gruntwork-io/terragrunt/internal/telemetry"

	"errors"

	"charm.land/lipgloss/v2/tree"
	"github.com/gruntwork-io/terragrunt/internal/cli/commands/discoverysetup"
	"github.com/gruntwork-io/terragrunt/internal/component"
	"github.com/gruntwork-io/terragrunt/internal/discovery"
	"github.com/gruntwork-io/terragrunt/internal/os/stdout"
	"github.com/gruntwork-io/terragrunt/internal/queue"
	"github.com/gruntwork-io/terragrunt/internal/spinner"
	"github.com/gruntwork-io/terragrunt/internal/venv"
	"github.com/gruntwork-io/terragrunt/internal/view/dag"
	"github.com/gruntwork-io/terragrunt/pkg/config"
	"github.com/gruntwork-io/terragrunt/pkg/log"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// Run runs the list command.
func Run(ctx context.Context, l log.Logger, v *venv.Venv, s *config.Store, opts *Options) error {
	d, err := discovery.NewForDiscoveryCommand(l, v.FS, &discovery.DiscoveryCommandOptions{
		WorkingDir:        opts.WorkingDir,
		QueueConstructAs:  opts.QueueConstructAs,
		NoHidden:          opts.NoHidden,
		WithRequiresParse: opts.Dependencies || opts.Mode == ModeDAG,
		WithRelationships: opts.Dependencies || opts.Mode == ModeDAG,
		DiscoveryBoundary: opts.DiscoveryBoundary,
		Filters:           opts.Filters,
	})
	if err != nil {
		return err
	}

	d, cleanupWorktrees, err := discoverysetup.Worktrees(ctx, l, v, s, opts.TerragruntOptions, d)

	defer cleanupWorktrees(ctx)

	if err != nil {
		return err
	}

	var (
		components  component.Components
		discoverErr error
	)

	// Wrap discovery with telemetry
	err = telemetry.TelemeterFromContext(ctx).Collect(ctx, l, "list_discover", map[string]any{
		"working_dir":  opts.WorkingDir,
		"no_hidden":    opts.NoHidden,
		"dependencies": opts.Dependencies || opts.Mode == ModeDAG,
	}, func(ctx context.Context, l log.Logger) error {
		discoverErr = spinner.ShowAfter(ctx, l, spinner.Messages{
			Working: "Discovering units...",
			Done:    "Discovered units",
		}, func() error {
			var err error

			components, err = d.Discover(ctx, l, v, s, opts.TerragruntOptions)

			return err
		})

		if span := trace.SpanFromContext(ctx); span.IsRecording() {
			span.SetAttributes(attribute.Int("component_count", len(components)))
		}

		return discoverErr
	})
	if err != nil {
		// Discover returns no components with this error, so logging it
		// and carrying on would print an empty result.
		if coexistenceErr, ok := errors.AsType[discovery.CoexistenceError](err); ok {
			return coexistenceErr
		}

		l.Debugf("Errors encountered while discovering components:\n%s", err)
	}

	order := dependenciesFirst

	switch opts.Mode {
	case ModeNormal:
		components = components.Sort()
	case ModeDAG:
		err = telemetry.TelemeterFromContext(ctx).Collect(ctx, l, "list_mode_dag", map[string]any{
			"working_dir":  opts.WorkingDir,
			"config_count": len(components),
		}, func(ctx context.Context, l log.Logger) error {
			q, queueErr := queue.NewQueue(v.FS, components)
			if queueErr != nil {
				return queueErr
			}

			components = q.Components()

			if !slices.ContainsFunc(q.Entries, (*queue.Entry).IsUp) {
				order = dependentsFirst
			}

			return nil
		})
		if err != nil {
			return err
		}
	default:
		// This should never happen, because of validation in the command.
		// If it happens, we want to throw so we can fix the validation.
		return errors.New("invalid mode: " + opts.Mode)
	}

	var listedComponents dag.ListedComponents

	err = telemetry.TelemeterFromContext(ctx).
		Collect(ctx, l, "list_discovered_to_listed", map[string]any{
			"working_dir":  opts.WorkingDir,
			"config_count": len(components),
		}, func(ctx context.Context, l log.Logger) error {
			listedComponents = discoveredToListed(l, components, opts)

			if span := trace.SpanFromContext(ctx); span.IsRecording() {
				span.SetAttributes(attribute.Int("listed_count", len(listedComponents)))
			}

			return nil
		})
	if err != nil {
		return err
	}

	switch opts.Format {
	case FormatText:
		return outputText(l, v, listedComponents)
	case FormatTree:
		return outputTree(l, v, opts, listedComponents, order)
	case FormatLong:
		return outputLong(l, v, opts, listedComponents)
	case FormatDot:
		return outputDot(v, listedComponents)
	default:
		// This should never happen, because of validation in the command.
		// If it happens, we want to throw so we can fix the validation.
		return errors.New("invalid format: " + opts.Format)
	}
}

// treeOrder is the order in which a DAG tree nests units.
type treeOrder int

const (
	// dependenciesFirst nests each unit below its dependencies, the order of an apply.
	dependenciesFirst treeOrder = iota
	// dependentsFirst nests each unit below its dependents, the order of a destroy.
	dependentsFirst
)

func discoveredToListed(
	l log.Logger,
	components component.Components,
	opts *Options,
) dag.ListedComponents {
	listedComponents := make(dag.ListedComponents, 0, len(components))

	for _, c := range components {
		excluded := false

		if opts.QueueConstructAs != "" {
			if unit, ok := c.(*component.Unit); ok {
				if cfg := unit.Config(); cfg != nil && cfg.Exclude != nil {
					if cfg.Exclude.Excludes(opts.QueueConstructAs) {
						if opts.Format != FormatDot {
							continue
						}

						excluded = true
					}
				}
			}
		}

		listedCfg := &dag.ListedComponent{
			Type:     c.Kind(),
			Path:     discovery.RelPathForComponent(l, c, opts.WorkingDir, c.Path(), "component"),
			Excluded: excluded,
		}

		if len(c.Dependencies()) == 0 {
			listedComponents = append(listedComponents, listedCfg)

			continue
		}

		listedCfg.Dependencies = make([]*dag.ListedComponent, len(c.Dependencies()))

		desc := fmt.Sprintf("dependency of unit %q", c.Path())
		for i, dep := range c.Dependencies() {
			depExcluded := false

			if opts.QueueConstructAs != "" {
				if depUnit, ok := dep.(*component.Unit); ok {
					if depCfg := depUnit.Config(); depCfg != nil && depCfg.Exclude != nil {
						if depCfg.Exclude.Excludes(opts.QueueConstructAs) {
							depExcluded = true
						}
					}
				}
			}

			listedCfg.Dependencies[i] = &dag.ListedComponent{
				Type:     dep.Kind(),
				Path:     discovery.RelPathForComponent(l, dep, opts.WorkingDir, dep.Path(), desc),
				Excluded: depExcluded,
			}
		}

		sort.SliceStable(listedCfg.Dependencies, func(i, j int) bool {
			return listedCfg.Dependencies[i].Path < listedCfg.Dependencies[j].Path
		})

		listedComponents = append(listedComponents, listedCfg)
	}

	return listedComponents
}

// outputText outputs the discovered components in text format.
func outputText(l log.Logger, v *venv.Venv, components dag.ListedComponents) error {
	colorizer := dag.NewColorizer(stdout.ShouldColor(l, v))

	return renderTabular(v, v.Writers.Writer, components, colorizer)
}

// outputLong outputs the discovered components in long format.
func outputLong(l log.Logger, v *venv.Venv, opts *Options, components dag.ListedComponents) error {
	colorizer := dag.NewColorizer(stdout.ShouldColor(l, v))

	return renderLong(v.Writers.Writer, opts, components, colorizer)
}

// renderLong renders the components in a long format.
func renderLong(
	w io.Writer,
	opts *Options,
	components dag.ListedComponents,
	c *dag.Colorizer,
) error {
	var buf strings.Builder

	longestPathLen := getLongestPathLen(components)

	buf.WriteString(buildLongHeadings(opts, c, longestPathLen))

	for _, component := range components {
		buf.WriteString(c.ColorizeType(component.Type))
		buf.WriteString(" " + c.Colorize(component))

		if opts.Dependencies && len(component.Dependencies) > 0 {
			colorizedDeps := make([]string, 0, len(component.Dependencies))

			for _, dep := range component.Dependencies {
				colorizedDeps = append(colorizedDeps, c.Colorize(dep))
			}

			const extraDependenciesPadding = 2

			dependenciesPadding := (longestPathLen - len(component.Path)) + extraDependenciesPadding
			for range dependenciesPadding {
				buf.WriteString(" ")
			}

			buf.WriteString(strings.Join(colorizedDeps, ", "))
		}

		buf.WriteString("\n")
	}

	_, err := w.Write([]byte(buf.String()))

	return err
}

// buildLongHeadings renders the headings for the long format.
func buildLongHeadings(opts *Options, c *dag.Colorizer, longestPathLen int) string {
	var buf strings.Builder

	buf.WriteString(c.ColorizeHeading("Type  Path"))

	if opts.Dependencies {
		const extraDependenciesPadding = 2

		dependenciesPadding := (longestPathLen - len("Path")) + extraDependenciesPadding
		for range dependenciesPadding {
			buf.WriteString(" ")
		}

		buf.WriteString(c.ColorizeHeading("Dependencies"))
	}

	buf.WriteString("\n")

	return buf.String()
}

// renderTabular renders the components in a tabular format.
func renderTabular(
	v *venv.Venv,
	w io.Writer,
	components dag.ListedComponents,
	c *dag.Colorizer,
) error {
	var buf strings.Builder

	maxCols, colWidth := getMaxCols(v, components)

	for i, component := range components {
		if i > 0 && i%maxCols == 0 {
			buf.WriteString("\n")
		}

		buf.WriteString(c.Colorize(component))

		// Add padding until the length of maxCols
		padding := colWidth - len(component.Path)
		for range padding {
			buf.WriteString(" ")
		}
	}

	buf.WriteString("\n")

	_, err := w.Write([]byte(buf.String()))

	return err
}

// outputTree outputs the discovered components in tree format.
func outputTree(
	l log.Logger,
	v *venv.Venv,
	opts *Options,
	components dag.ListedComponents,
	order treeOrder,
) error {
	s := dag.NewTreeStyler(stdout.ShouldColor(l, v))

	return renderTree(v.Writers.Writer, opts, components, s, order)
}

// outputDot outputs the discovered components in GraphViz DOT format.
func outputDot(v *venv.Venv, components dag.ListedComponents) error {
	return dag.RenderDot(v.Writers.Writer, components)
}

// generateTree creates a tree structure from dag.ListedComponents
func generateTree(components dag.ListedComponents, s *dag.TreeStyler) *tree.Tree {
	root := tree.Root(".")
	nodes := make(map[string]*tree.Tree)

	for _, c := range components {
		parts := preProcessPath(c.Path)
		if len(parts.segments) == 0 || (len(parts.segments) == 1 && parts.segments[0] == ".") {
			continue
		}

		currentPath := "."
		currentNode := root

		for i, segment := range parts.segments {
			nextPath := filepath.Join(currentPath, segment)
			if _, exists := nodes[nextPath]; !exists {
				componentType := component.StackKind

				if c.Type == component.UnitKind && i == len(parts.segments)-1 {
					componentType = component.UnitKind
				}

				tmpCfg := &dag.ListedComponent{
					Type: componentType,
					Path: segment,
				}

				newNode := tree.New().Root(s.Colorizer().Colorize(tmpCfg))
				nodes[nextPath] = newNode
				currentNode.Child(newNode)
			}

			currentNode = nodes[nextPath]
			currentPath = nextPath
		}
	}

	return root
}

// pathParts holds the pre-processed parts of a component path.
type pathParts struct {
	dir      string
	base     string
	segments []string
}

// preProcessPath splits a path into its components.
func preProcessPath(path string) pathParts {
	dir := filepath.Dir(path)
	base := filepath.Base(path)
	segments := strings.Split(path, string(os.PathSeparator))

	return pathParts{
		dir:      dir,
		base:     base,
		segments: segments,
	}
}

// renderTree renders the components in a tree format.
func renderTree(
	w io.Writer,
	opts *Options,
	components dag.ListedComponents,
	s *dag.TreeStyler,
	order treeOrder,
) error {
	var t *tree.Tree

	if opts.Mode == ModeDAG {
		if order == dependentsFirst {
			components = invertDependencies(components)
		}

		t = dag.GenerateDAGTree(components, s)
	} else {
		t = generateTree(components, s)
	}

	t = s.Style(t)

	_, err := w.Write([]byte(t.String() + "\n"))
	if err != nil {
		return err
	}

	return nil
}

// invertDependencies returns copies of components whose Dependencies list the
// components that depend on them. [dag.GenerateDAGTree] then nests each unit
// below its dependents, as [dag.FromComponentsReversed] does for the destroy
// order of a run. An edge to a component missing from components is dropped.
func invertDependencies(components dag.ListedComponents) dag.ListedComponents {
	inverted := make(dag.ListedComponents, len(components))
	byPath := make(map[string]*dag.ListedComponent, len(components))

	for i, c := range components {
		inverted[i] = &dag.ListedComponent{
			Type:     c.Type,
			Path:     c.Path,
			Excluded: c.Excluded,
		}
		byPath[c.Path] = inverted[i]
	}

	for i, c := range components {
		for _, dep := range c.Dependencies {
			if target, ok := byPath[dep.Path]; ok {
				target.Dependencies = append(target.Dependencies, inverted[i])
			}
		}
	}

	return inverted
}

// getMaxCols returns the maximum number of columns
// that can be displayed in the terminal.
// It also returns the width of each column.
// The width is the longest path length + 2 for padding.
func getMaxCols(v *venv.Venv, components dag.ListedComponents) (int, int) {
	maxCols := 0

	terminalWidth := getTerminalWidth(v)
	longestPathLen := getLongestPathLen(components)

	const padding = 2

	colWidth := longestPathLen + padding

	if longestPathLen > 0 {
		maxCols = terminalWidth / colWidth
	}

	if maxCols == 0 {
		maxCols = 1
	}

	return maxCols, colWidth
}

// defaultTerminalWidth is the column count assumed when the run has no
// terminal to measure, as in a pipe or a CI log.
const defaultTerminalWidth = 80

// getTerminalWidth returns the width of the terminal.
func getTerminalWidth(v *venv.Venv) int {
	v.RequireTerminal()

	if cols := v.Terminal.Width(); cols > 0 {
		return cols
	}

	return defaultTerminalWidth
}

// getLongestPathLen returns the length of the
// longest path in the list of components.
func getLongestPathLen(components dag.ListedComponents) int {
	longest := 0

	for _, c := range components {
		if len(c.Path) > longest {
			longest = len(c.Path)
		}
	}

	return longest
}
