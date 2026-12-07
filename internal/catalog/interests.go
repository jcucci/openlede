package catalog

import (
	_ "embed"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"

	"gopkg.in/yaml.v3"

	"github.com/jcucci/openlede/internal/config"
)

//go:embed interests.yaml
var embeddedInterestsYAML []byte

const (
	// MaxInterestDepth bounds nesting in the curated catalog (General -> Subtopic -> Specific).
	MaxInterestDepth = 3

	// MaxInterestWeight mirrors the web UI upper bound for priority weights.
	MaxInterestWeight = 20.0
)

// ErrUnknownInterestPath is returned when a requested path does not exist in the catalog.
var ErrUnknownInterestPath = errors.New("unknown catalog interest path")

// InterestNode represents a curated interest in OpenLede's General -> Specific taxonomy.
// Its fields align with config.InterestConfig and store.Interest, plus computed path metadata.
type InterestNode struct {
	Name        string         `yaml:"name" json:"name"`
	Slug        string         `yaml:"slug,omitempty" json:"slug"`
	Description string         `yaml:"description,omitempty" json:"description,omitempty"`
	Keywords    []string       `yaml:"keywords" json:"keywords"`
	Exclude     []string       `yaml:"exclude,omitempty" json:"exclude,omitempty"`
	Weight      float64        `yaml:"weight,omitempty" json:"weight"`
	MaxStories  int            `yaml:"max_stories,omitempty" json:"max_stories,omitempty"`
	Children    []InterestNode `yaml:"children,omitempty" json:"children,omitempty"`

	// Computed on load from hierarchy position (never stored directly in YAML).
	Path       string `yaml:"-" json:"path"`
	ParentPath string `yaml:"-" json:"parent_path,omitempty"`
	SlugPath   string `yaml:"-" json:"slug_path"`
	Depth      int    `yaml:"-" json:"depth"`
}

// ToConfig converts the curated node (and its subtree) into config.InterestConfig.
func (n InterestNode) ToConfig() config.InterestConfig {
	out := config.InterestConfig{
		Name:       n.Name,
		Slug:       n.Slug,
		Keywords:   cloneStrings(n.Keywords),
		Exclude:    cloneStrings(n.Exclude),
		Weight:     n.Weight,
		MaxStories: n.MaxStories,
	}
	if len(n.Children) > 0 {
		out.Children = make([]config.InterestConfig, len(n.Children))
		for i, ch := range n.Children {
			out.Children[i] = ch.ToConfig()
		}
	}
	return out
}

func (n InterestNode) clone() InterestNode {
	cp := n.cloneShallow()
	if len(n.Children) > 0 {
		cp.Children = make([]InterestNode, len(n.Children))
		for i, ch := range n.Children {
			cp.Children[i] = ch.clone()
		}
	}
	return cp
}

func (n InterestNode) cloneShallow() InterestNode {
	cp := n
	cp.Keywords = cloneStrings(n.Keywords)
	cp.Exclude = cloneStrings(n.Exclude)
	cp.Children = nil
	return cp
}

func cloneStrings(src []string) []string {
	if len(src) == 0 {
		return nil
	}
	out := make([]string, len(src))
	copy(out, src)
	return out
}

type interestsFile struct {
	Interests []InterestNode `yaml:"interests"`
}

// InterestCatalog holds the validated, indexed curated interest hierarchy.
type InterestCatalog struct {
	roots      []InterestNode
	flat       []InterestNode
	byPath     map[string]int
	bySlugPath map[string]int
}

var (
	defaultInterestsOnce sync.Once
	defaultInterestsCat  *InterestCatalog
	defaultInterestsErr  error
)

// DefaultInterests returns the embedded curated interest catalog, panicking only if
// the compiled-in YAML were somehow malformed (covered by unit tests).
func DefaultInterests() *InterestCatalog {
	cat, err := LoadInterests()
	if err != nil {
		panic(fmt.Sprintf("catalog: invalid embedded interests.yaml: %v", err))
	}
	return cat
}

// LoadInterests parses and validates the embedded interests.yaml taxonomy once and caches it.
func LoadInterests() (*InterestCatalog, error) {
	defaultInterestsOnce.Do(func() {
		defaultInterestsCat, defaultInterestsErr = ParseInterestsYAML(embeddedInterestsYAML)
	})
	return defaultInterestsCat, defaultInterestsErr
}

// ParseInterestsYAML parses, normalizes, and validates a curated interest taxonomy YAML document.
func ParseInterestsYAML(data []byte) (*InterestCatalog, error) {
	var doc interestsFile
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("parse interests catalog YAML: %w", err)
	}
	if len(doc.Interests) == 0 {
		return nil, errors.New("interests catalog must contain at least one top-level category")
	}

	cat := &InterestCatalog{
		byPath:     make(map[string]int),
		bySlugPath: make(map[string]int),
	}
	seenLowerPaths := make(map[string]string)
	seenRootSlugs := make(map[string]struct{})

	roots := make([]InterestNode, len(doc.Interests))
	for i, raw := range doc.Interests {
		node, err := cat.buildNode(raw, "", "", 1, seenLowerPaths, seenRootSlugs)
		if err != nil {
			return nil, err
		}
		roots[i] = node
	}
	cat.roots = roots
	return cat, nil
}

func (c *InterestCatalog) buildNode(
	raw InterestNode,
	parentPath string,
	parentSlugPath string,
	depth int,
	seenLowerPaths map[string]string,
	siblingSlugs map[string]struct{},
) (InterestNode, error) {
	if depth > MaxInterestDepth {
		return InterestNode{}, fmt.Errorf("interest %q under %q exceeds max depth %d", raw.Name, parentPath, MaxInterestDepth)
	}

	name := strings.TrimSpace(raw.Name)
	if name == "" {
		return InterestNode{}, fmt.Errorf("interest under %q has empty name", parentPath)
	}
	if strings.Contains(name, " > ") || strings.ContainsRune(name, '\x00') {
		return InterestNode{}, fmt.Errorf("interest %q contains forbidden characters", name)
	}

	path := name
	if parentPath != "" {
		path = parentPath + " > " + name
	}

	lowerPath := strings.ToLower(path)
	if prev, dup := seenLowerPaths[lowerPath]; dup {
		return InterestNode{}, fmt.Errorf("duplicate interest path %q (conflicts with %q)", path, prev)
	}
	seenLowerPaths[lowerPath] = path

	slug := strings.TrimSpace(raw.Slug)
	if slug == "" {
		slug = config.Slugify(name)
	} else {
		slug = config.Slugify(slug)
	}
	if slug == "" {
		return InterestNode{}, fmt.Errorf("interest %q has empty slug", path)
	}
	if _, dup := siblingSlugs[slug]; dup {
		return InterestNode{}, fmt.Errorf("duplicate sibling slug %q for %q", slug, path)
	}
	siblingSlugs[slug] = struct{}{}

	slugPath := slug
	if parentSlugPath != "" {
		slugPath = parentSlugPath + "/" + slug
	}
	if _, dup := c.bySlugPath[slugPath]; dup {
		return InterestNode{}, fmt.Errorf("duplicate slug path %q for %q", slugPath, path)
	}

	weight := raw.Weight
	if math.IsNaN(weight) || math.IsInf(weight, 0) || weight <= 0 || weight > MaxInterestWeight {
		return InterestNode{}, fmt.Errorf("interest %q has invalid weight %v (must be in (0, %v])", path, raw.Weight, MaxInterestWeight)
	}
	if raw.MaxStories < 0 {
		return InterestNode{}, fmt.Errorf("interest %q has invalid max_stories %d", path, raw.MaxStories)
	}

	keywords, err := validateTermList(raw.Keywords, true, path, "keywords")
	if err != nil {
		return InterestNode{}, err
	}
	exclude, err := validateTermList(raw.Exclude, false, path, "exclude")
	if err != nil {
		return InterestNode{}, err
	}

	node := InterestNode{
		Name:        name,
		Slug:        slug,
		Description: strings.TrimSpace(raw.Description),
		Keywords:    keywords,
		Exclude:     exclude,
		Weight:      weight,
		MaxStories:  raw.MaxStories,
		Path:        path,
		ParentPath:  parentPath,
		SlugPath:    slugPath,
		Depth:       depth,
	}

	// Reserve preorder index before recursing so parents always precede children in Flat().
	idx := len(c.flat)
	c.flat = append(c.flat, InterestNode{})
	c.byPath[path] = idx
	c.bySlugPath[slugPath] = idx

	if len(raw.Children) > 0 {
		childSlugs := make(map[string]struct{}, len(raw.Children))
		children := make([]InterestNode, len(raw.Children))
		for i, ch := range raw.Children {
			built, err := c.buildNode(ch, path, slugPath, depth+1, seenLowerPaths, childSlugs)
			if err != nil {
				return InterestNode{}, err
			}
			children[i] = built
		}
		node.Children = children
	}

	c.flat[idx] = node
	return node, nil
}

func validateTermList(raw []string, required bool, path, field string) ([]string, error) {
	if required && len(raw) == 0 {
		return nil, fmt.Errorf("interest %q must define at least one entry in %s", path, field)
	}
	if len(raw) == 0 {
		return nil, nil
	}
	out := make([]string, 0, len(raw))
	seen := make(map[string]struct{}, len(raw))
	for _, term := range raw {
		trimmed := strings.TrimSpace(term)
		if trimmed == "" {
			return nil, fmt.Errorf("interest %q contains a blank entry in %s", path, field)
		}
		lower := strings.ToLower(trimmed)
		if _, dup := seen[lower]; dup {
			return nil, fmt.Errorf("interest %q contains duplicate entry %q in %s", path, trimmed, field)
		}
		seen[lower] = struct{}{}
		out = append(out, trimmed)
	}
	return out, nil
}

// Roots returns a deep copy of the top-level curated interest categories and their subtrees.
func (c *InterestCatalog) Roots() []InterestNode {
	if c == nil {
		return nil
	}
	out := make([]InterestNode, len(c.roots))
	for i, root := range c.roots {
		out[i] = root.clone()
	}
	return out
}

// Flat returns a deep copy of every curated interest in top-down preorder (parents before children).
func (c *InterestCatalog) Flat() []InterestNode {
	if c == nil {
		return nil
	}
	out := make([]InterestNode, len(c.flat))
	for i, n := range c.flat {
		out[i] = n.cloneShallow()
	}
	return out
}

// ByPath looks up a curated interest node by its canonical "Parent > Child" path.
func (c *InterestCatalog) ByPath(path string) (InterestNode, bool) {
	if c == nil {
		return InterestNode{}, false
	}
	idx, ok := c.byPath[strings.TrimSpace(path)]
	if !ok {
		return InterestNode{}, false
	}
	return c.flat[idx].clone(), true
}

// BySlugPath looks up a curated interest node by its slash-delimited slug path (e.g. "sports/rugby/nz-all-blacks").
func (c *InterestCatalog) BySlugPath(slugPath string) (InterestNode, bool) {
	if c == nil {
		return InterestNode{}, false
	}
	idx, ok := c.bySlugPath[strings.TrimSpace(slugPath)]
	if !ok {
		return InterestNode{}, false
	}
	return c.flat[idx].clone(), true
}

// Ancestors returns the ancestor chain for path in top-down order (root first, immediate parent last),
// excluding the node itself. Returns nil if path is top-level or not found.
func (c *InterestCatalog) Ancestors(path string) []InterestNode {
	if c == nil {
		return nil
	}
	idx, ok := c.byPath[strings.TrimSpace(path)]
	if !ok {
		return nil
	}
	var rev []InterestNode
	cur := c.flat[idx].ParentPath
	for cur != "" {
		pidx, ok := c.byPath[cur]
		if !ok {
			break
		}
		p := c.flat[pidx].cloneShallow()
		rev = append(rev, p)
		cur = p.ParentPath
	}
	for i, j := 0, len(rev)-1; i < j; i, j = i+1, j-1 {
		rev[i], rev[j] = rev[j], rev[i]
	}
	return rev
}

// ResolveWithAncestors expands a list of selected catalog paths to include all required
// ancestors, deduplicated and ordered top-down (catalog preorder, so parents always precede children).
// Empty/whitespace entries are ignored; unknown paths return ErrUnknownInterestPath.
func (c *InterestCatalog) ResolveWithAncestors(paths []string) ([]InterestNode, error) {
	if c == nil {
		return nil, errors.New("nil interest catalog")
	}
	included := make(map[int]struct{}, len(paths)*2)
	for _, raw := range paths {
		p := strings.TrimSpace(raw)
		if p == "" {
			continue
		}
		idx, ok := c.byPath[p]
		if !ok {
			return nil, fmt.Errorf("%w: %q", ErrUnknownInterestPath, p)
		}
		included[idx] = struct{}{}
		cur := c.flat[idx].ParentPath
		for cur != "" {
			pidx, ok := c.byPath[cur]
			if !ok {
				break
			}
			included[pidx] = struct{}{}
			cur = c.flat[pidx].ParentPath
		}
	}
	if len(included) == 0 {
		return nil, nil
	}
	out := make([]InterestNode, 0, len(included))
	for i, node := range c.flat {
		if _, ok := included[i]; ok {
			out = append(out, node.cloneShallow())
		}
	}
	return out, nil
}
