package config

import (
	"fmt"
	"strings"
	"time"
)

// Built-in bundle limits, used for every value neither the global bundle block
// nor a matching repository_overrides entry sets.
const (
	DefaultBundleMaxTasks           = 3
	DefaultBundleMaxProductionLines = 600
	DefaultBundleMaxWait            = 2 * time.Hour
)

// BundleRaw is the bundle block as written, globally or in one
// repository_overrides entry. A field left out inherits.
type BundleRaw struct {
	MaxTasks           *int    `yaml:"max_tasks"`
	MaxProductionLines *int    `yaml:"max_production_lines"`
	MaxWait            *string `yaml:"max_wait"`
	MergingDeploys     *bool   `yaml:"merging_deploys"`
}

// Bundle is the resolved limits on rolling small tasks into one pull request.
// `axi triage` enforces the first three; MergingDeploys is only reported, for
// the callers that decide when to merge.
type Bundle struct {
	// MaxTasks is the most tasks one branch may carry; 1 disables grouping.
	MaxTasks int
	// MaxProductionLines is the size limit of a branch that carries more than
	// one task. A single task is never limited.
	MaxProductionLines int
	// MaxWait is how long a held fix may wait for company before it is
	// overdue; 0 means it may not wait at all.
	MaxWait time.Duration
	// MergingDeploys says that merging to this project's base deploys it.
	MergingDeploys bool
}

// DefaultBundle returns the built-in bundle limits.
func DefaultBundle() Bundle {
	return Bundle{
		MaxTasks:           DefaultBundleMaxTasks,
		MaxProductionLines: DefaultBundleMaxProductionLines,
		MaxWait:            DefaultBundleMaxWait,
	}
}

// OrDefault returns the built-in limits for the zero Bundle. A resolved one
// always has at least one task, so it is returned unchanged.
func (b Bundle) OrDefault() Bundle {
	if b.MaxTasks == 0 {
		return DefaultBundle()
	}
	return b
}

// resolve overlays the fields raw sets on base.
func (raw BundleRaw) resolve(base Bundle) (Bundle, error) {
	if raw.MaxTasks != nil {
		if *raw.MaxTasks < 1 {
			return base, fmt.Errorf("max_tasks must be 1 (no grouping) or more, got %d", *raw.MaxTasks)
		}
		base.MaxTasks = *raw.MaxTasks
	}
	if raw.MaxProductionLines != nil {
		if *raw.MaxProductionLines < 1 {
			return base, fmt.Errorf("max_production_lines must be 1 or more, got %d", *raw.MaxProductionLines)
		}
		base.MaxProductionLines = *raw.MaxProductionLines
	}
	if raw.MaxWait != nil {
		d, err := time.ParseDuration(strings.TrimSpace(*raw.MaxWait))
		if err != nil {
			return base, fmt.Errorf("parse max_wait %q: %w", *raw.MaxWait, err)
		}
		if d < 0 {
			return base, fmt.Errorf("max_wait must be 0 (no waiting) or a positive duration, got %q", *raw.MaxWait)
		}
		base.MaxWait = d
	}
	if raw.MergingDeploys != nil {
		base.MergingDeploys = *raw.MergingDeploys
	}
	return base, nil
}

// BundleForRemote resolves the bundle limits for remoteURL field by field: a
// matching repository_overrides entry, then the global bundle block, then the
// built-in defaults.
func (g *GlobalConfig) BundleForRemote(remoteURL string) Bundle {
	if g == nil {
		return DefaultBundle()
	}
	global := g.Bundle.OrDefault()
	key, err := normalizeRepositoryRemote(remoteURL)
	if err != nil {
		return global
	}
	// Overrides were validated when the config loaded.
	resolved, err := g.RepositoryOverrides[key].Bundle.resolve(global)
	if err != nil {
		return global
	}
	return resolved
}
