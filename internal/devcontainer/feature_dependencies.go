package devcontainer

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"path"
	"slices"

	"github.com/google/go-containerregistry/pkg/name"
)

// A feature controls its own installer already. Its metadata must not grant
// the Crewship server implicit access to a different OCI collection. A caller
// can explicitly declare such a dependency through the existing feature input.
func sameFeatureCollection(parent, child name.Reference) bool {
	p, c := parent.Context(), child.Context()
	return p.RegistryStr() == c.RegistryStr() &&
		path.Dir(p.RepositoryStr()) == path.Dir(c.RepositoryStr())
}

func featureGraphReference(ref string) (name.Reference, error) {
	parsed, err := name.ParseReference(ref, name.StrictValidation)
	if err != nil {
		return nil, fmt.Errorf("invalid OCI feature dependency reference %q: %w", ref, err)
	}
	return parsed, nil
}

func requireFeatureDigest(feature *ResolvedFeature) error {
	if !digestRe.MatchString(feature.Digest) {
		return fmt.Errorf("feature %q has no verified OCI manifest digest", feature.Ref)
	}
	ref, err := featureGraphReference(feature.Ref)
	if err != nil {
		return err
	}
	if pinned, ok := ref.(name.Digest); ok && feature.Digest != pinned.DigestStr() {
		return fmt.Errorf("feature %q manifest digest does not match its pin", feature.Ref)
	}
	return nil
}

type featureDependencyGraph struct {
	features map[string]*ResolvedFeature
	explicit map[string]bool
	options  map[string]map[string]any
	visiting map[string]bool
	done     map[string]bool
	order    []*ResolvedFeature
	added    int
}

func (p *Provisioner) resolveFeatureDependencies(ctx context.Context, roots []*ResolvedFeature, options map[string]map[string]any) ([]*ResolvedFeature, error) {
	if !slices.ContainsFunc(roots, func(f *ResolvedFeature) bool { return len(f.Metadata.DependsOn) != 0 }) {
		return SortFeatures(roots), nil
	}
	graph := featureDependencyGraph{
		features: make(map[string]*ResolvedFeature, len(roots)),
		explicit: make(map[string]bool, len(roots)),
		options:  options,
		visiting: make(map[string]bool),
		done:     make(map[string]bool),
	}
	for _, root := range roots {
		ref := featureRefKey(root.Ref)
		if prior := graph.features[ref]; prior != nil && prior.Ref != root.Ref {
			return nil, fmt.Errorf("feature dependency graph has conflicting references %q and %q", prior.Ref, root.Ref)
		}
		graph.features[ref] = root
		graph.explicit[root.Ref] = true
	}
	for _, feature := range roots {
		if err := graph.visit(ctx, p, feature); err != nil {
			return nil, err
		}
	}
	// The commit installer and Dockerfile renderer both stage files by feature
	// ID. Two different OCI refs with one ID cannot safely share that path.
	ids := make(map[string]string, len(graph.order))
	for _, feature := range graph.order {
		id := feature.Metadata.ID
		if prior := ids[id]; prior != "" && prior != feature.Ref {
			return nil, fmt.Errorf("feature dependency graph has conflicting feature ID %q for %q and %q", id, prior, feature.Ref)
		}
		ids[id] = feature.Ref
	}
	return orderFeatureDependencies(graph.order), nil
}

func (g *featureDependencyGraph) visit(ctx context.Context, p *Provisioner, feature *ResolvedFeature) error {
	ref := featureRefKey(feature.Ref)
	if g.visiting[ref] {
		return fmt.Errorf("feature dependency cycle at %q", feature.Ref)
	}
	if g.done[ref] {
		return nil
	}
	if err := requireFeatureDigest(feature); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	g.visiting[ref] = true
	for _, childRef := range slices.Sorted(maps.Keys(feature.Metadata.DependsOn)) {
		child, err := g.dependency(ctx, p, feature.Ref, childRef, feature.Metadata.DependsOn[childRef])
		if err != nil {
			return err
		}
		if err := g.visit(ctx, p, child); err != nil {
			return err
		}
	}
	delete(g.visiting, ref)
	g.done[ref] = true
	g.order = append(g.order, feature)
	return nil
}

func (g *featureDependencyGraph) dependency(ctx context.Context, p *Provisioner, parentRef, childRef string, options map[string]any) (*ResolvedFeature, error) {
	child, err := featureGraphReference(childRef)
	if err != nil {
		return nil, err
	}
	parent, err := featureGraphReference(parentRef)
	if err != nil {
		return nil, err
	}
	if !g.explicit[childRef] && !sameFeatureCollection(parent, child) {
		return nil, fmt.Errorf("feature %q requires %q outside its OCI collection; declare that dependency explicitly", parentRef, childRef)
	}
	if isCommonUtilsRef(childRef) {
		cfg := &Config{Features: map[string]map[string]any{childRef: maps.Clone(options)}}
		if _, err := cfg.NormalizeDeclaredAgentUser(); err != nil {
			return nil, err
		}
		options = cfg.Features[childRef]
	}
	key := featureRefKey(childRef)
	if existing := g.features[key]; existing != nil {
		if existing.Ref != childRef {
			return nil, fmt.Errorf("feature %q requires %q but the graph selects %q", parentRef, childRef, existing.Ref)
		}
		matches, err := sameFeatureDependencyOptions(g.options[childRef], options)
		if err != nil {
			return nil, err
		}
		if !matches {
			return nil, fmt.Errorf("feature %q requires conflicting options for %q", parentRef, childRef)
		}
		return existing, nil
	}
	if g.added >= 64 {
		return nil, fmt.Errorf("feature dependency graph exceeds 64 transitive declarations")
	}
	found, err := p.downloader.Download(ctx, childRef, options)
	if err != nil {
		return nil, err
	}
	g.features[key] = found
	g.options[childRef] = options
	g.added++
	return found, nil
}

func sameFeatureDependencyOptions(left, right map[string]any) (bool, error) {
	if len(left) == 0 && len(right) == 0 {
		return true, nil
	}
	a, err := json.Marshal(left)
	if err != nil {
		return false, fmt.Errorf("encode feature dependency options: %w", err)
	}
	b, err := json.Marshal(right)
	if err != nil {
		return false, fmt.Errorf("encode feature dependency options: %w", err)
	}
	return string(a) == string(b), nil
}

func orderFeatureDependencies(ordered []*ResolvedFeature) []*ResolvedFeature {
	// Hard dependencies are already ordered. Fold them into the existing soft
	// sort and keep the hard order if contradictory soft hints form a cycle.
	clones := make([]*ResolvedFeature, len(ordered))
	for i, original := range ordered {
		feature := *original
		feature.Metadata.InstallsAfter = append(slices.Clone(original.Metadata.InstallsAfter),
			slices.Sorted(maps.Keys(original.Metadata.DependsOn))...)
		clones[i] = &feature
	}
	sorted := SortFeatures(clones)
	seen := make(map[string]bool, len(sorted))
	for _, feature := range sorted {
		for ref := range feature.Metadata.DependsOn {
			if !seen[ref] {
				return ordered
			}
		}
		seen[feature.Ref] = true
	}
	return sorted
}

func featureDependencyHashSalt(features []*ResolvedFeature, options map[string]map[string]any) (string, error) {
	if !slices.ContainsFunc(features, func(f *ResolvedFeature) bool { return len(f.Metadata.DependsOn) != 0 }) {
		return "", nil
	}
	type selection struct {
		Ref, Digest string
		Options     map[string]any
	}
	selected := make([]selection, 0, len(features))
	for _, feature := range features {
		selected = append(selected, selection{feature.Ref, feature.Digest, options[feature.Ref]})
	}
	data, err := json.Marshal(selected)
	if err != nil {
		return "", fmt.Errorf("encode resolved feature dependencies: %w", err)
	}
	return "|feature-dependencies-v1:" + string(data), nil
}
