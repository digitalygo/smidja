package localworkspace

import (
	"context"
	"errors"
	"path"
	"path/filepath"
	"strings"
)

const maxIgnorePatternsPerSource = 8192

const maxIgnorePatternLength = 1024

const maxIgnorePatternSegments = 128

const maxIgnorePathSegments = 256

const maxIgnoreMatchSteps = 8_000_000

var errIgnoreBudgetExhausted = errors.New("ignore matching budget exhausted")

type ignorePattern struct {
	Negate   bool
	DirOnly  bool
	Anchored bool
	Pattern  string
	Base     string
}

type ignoreBudget struct {
	ctx   context.Context
	steps int
	limit int
}

func (b *ignoreBudget) add(amount int) error {
	if b == nil {
		return nil
	}
	before := b.steps
	b.steps += amount
	if b.limit > 0 && b.steps > b.limit {
		return errIgnoreBudgetExhausted
	}
	if b.ctx != nil && before/1024 != b.steps/1024 {
		if err := b.ctx.Err(); err != nil {
			return err
		}
	}
	return nil
}

func (b *ignoreBudget) step() error {
	return b.add(1)
}

func parseIgnoreData(data []byte, base string) []ignorePattern {
	patterns, _ := parseIgnoreDataBounded(data, base)
	return patterns
}

func parseIgnoreDataBounded(data []byte, base string) ([]ignorePattern, bool) {
	patterns := []ignorePattern{}
	overflow := false
	for rawLine := range strings.SplitSeq(string(data), "\n") {
		line := strings.TrimSuffix(rawLine, "\r")
		if strings.HasPrefix(line, "\\#") {
			line = line[1:]
		} else if strings.HasPrefix(line, "#") {
			continue
		}
		for strings.HasSuffix(line, " ") && !strings.HasSuffix(line, "\\ ") {
			line = strings.TrimSuffix(line, " ")
		}
		line = strings.ReplaceAll(line, "\\ ", " ")
		if strings.TrimSpace(line) == "" {
			continue
		}
		pattern := ignorePattern{Base: base}
		if strings.HasPrefix(line, "!") {
			pattern.Negate = true
			line = line[1:]
		} else if strings.HasPrefix(line, "\\!") {
			line = line[1:]
		}
		if strings.HasSuffix(line, "/") {
			pattern.DirOnly = true
			line = strings.TrimSuffix(line, "/")
		}
		if strings.HasPrefix(line, "/") {
			pattern.Anchored = true
			line = strings.TrimPrefix(line, "/")
		} else if strings.Contains(line, "/") {
			pattern.Anchored = true
		}
		if line == "" {
			continue
		}
		pattern.Pattern = line
		if len(pattern.Pattern) > maxIgnorePatternLength || strings.Count(pattern.Pattern, "/")+1 > maxIgnorePatternSegments {
			overflow = true
			continue
		}
		if len(patterns) >= maxIgnorePatternsPerSource {
			return patterns, true
		}
		patterns = append(patterns, pattern)
	}
	return patterns, overflow
}

func matchIgnoreSegments(patternParts []string, pathParts []string) bool {
	matched, _ := matchIgnoreSegmentsBudgeted(patternParts, pathParts, nil)
	return matched
}

func matchIgnoreSegmentsBudgeted(patternParts []string, pathParts []string, budget *ignoreBudget) (bool, error) {
	if budget != nil && budget.ctx != nil {
		if err := budget.ctx.Err(); err != nil {
			return false, err
		}
	}
	patternLen := len(patternParts)
	pathLen := len(pathParts)
	if patternLen > maxIgnorePatternSegments || pathLen > maxIgnorePathSegments {
		return false, errIgnoreBudgetExhausted
	}
	previous := make([]bool, pathLen+1)
	previous[pathLen] = true
	current := make([]bool, pathLen+1)
	for patternIndex := patternLen - 1; patternIndex >= 0; patternIndex-- {
		patternPart := patternParts[patternIndex]
		for pathIndex := pathLen; pathIndex >= 0; pathIndex-- {
			if err := budget.step(); err != nil {
				return false, err
			}
			if patternPart == "**" {
				matched := previous[pathIndex]
				if !matched && pathIndex < pathLen {
					matched = current[pathIndex+1]
				}
				current[pathIndex] = matched
				continue
			}
			if pathIndex >= pathLen || !previous[pathIndex+1] {
				current[pathIndex] = false
				continue
			}
			matched, err := matchIgnoreComponent(patternPart, pathParts[pathIndex], budget)
			if err != nil {
				return false, err
			}
			current[pathIndex] = matched
		}
		previous, current = current, previous
	}
	return previous[0], nil
}

func matchIgnoreComponent(pattern, name string, budget *ignoreBudget) (bool, error) {
	cost := len(pattern) + 1
	if strings.Contains(pattern, "*") {
		cost *= len(name) + 1
	}
	if err := budget.add(cost); err != nil {
		return false, err
	}
	matched, err := path.Match(pattern, name)
	return err == nil && matched, nil
}

func (p ignorePattern) matches(repoPath string, isDir bool) bool {
	matched, _ := p.matchesBudgeted(repoPath, isDir, nil)
	return matched
}

func (p ignorePattern) matchesBudgeted(repoPath string, isDir bool, budget *ignoreBudget) (bool, error) {
	if p.DirOnly && !isDir {
		return false, nil
	}
	relative := repoPath
	if p.Base != "." && p.Base != "" {
		if repoPath == p.Base {
			return false, nil
		}
		if err := budget.add(len(p.Base) + 1); err != nil {
			return false, err
		}
		prefix := p.Base + "/"
		if !strings.HasPrefix(repoPath, prefix) {
			return false, nil
		}
		relative = repoPath[len(prefix):]
	}
	if p.Anchored {
		if err := budget.add(len(p.Pattern) + len(relative)); err != nil {
			return false, err
		}
		return matchIgnoreSegmentsBudgeted(strings.Split(p.Pattern, "/"), strings.Split(relative, "/"), budget)
	}
	return matchIgnoreComponent(p.Pattern, path.Base(relative), budget)
}

type ignoreRules struct {
	workspace     *Workspace
	repo          *repoContext
	ctx           context.Context
	budget        *ignoreBudget
	cache         map[string][]ignorePattern
	evaluateCache map[string]bool
	exclude       []ignorePattern
	overflow      bool
}

func newIgnoreRules(workspace *Workspace, repo *repoContext, ctx context.Context) *ignoreRules {
	if ctx == nil {
		ctx = context.Background()
	}
	rules := &ignoreRules{workspace: workspace, repo: repo, ctx: ctx, budget: &ignoreBudget{ctx: ctx, limit: maxIgnoreMatchSteps}, cache: map[string][]ignorePattern{}, evaluateCache: map[string]bool{}}
	excludeRel := joinRel(repo.gitRel, filepath.Join("info", "exclude"))
	rules.exclude = rules.loadPatterns(excludeRel, ".")
	return rules
}

func (r *ignoreRules) loadPatterns(candidate, base string) []ignorePattern {
	if r.overflow || r.ctx.Err() != nil {
		return nil
	}
	info, err := r.workspace.pinned.lstat(candidate)
	if err != nil || !info.Mode().IsRegular() || hasHardLink(info) {
		return nil
	}
	limit := int64(r.workspace.maxBytes)
	if info.Size() > limit || r.budget.add(int(info.Size())) != nil {
		r.overflow = true
		return nil
	}
	data, err := r.workspace.readInternalBytes(candidate, limit)
	if err != nil {
		r.overflow = true
		return nil
	}
	if extra := int64(len(data)) - info.Size(); extra > 0 && r.budget.add(int(extra)) != nil {
		r.overflow = true
		return nil
	}
	patterns, overflow := parseIgnoreDataBounded(data, base)
	r.overflow = overflow
	return patterns
}

func (r *ignoreRules) patternsForDir(repoDir string) []ignorePattern {
	if cached, ok := r.cache[repoDir]; ok {
		return cached
	}
	workspaceDir := repoDir
	if r.repo.rootRel != "." {
		if repoDir == "." {
			workspaceDir = r.repo.rootRel
		} else {
			workspaceDir = joinRel(r.repo.rootRel, repoDir)
		}
	}
	patterns := r.loadPatterns(joinRel(workspaceDir, ".gitignore"), repoDir)
	r.cache[repoDir] = patterns
	return patterns
}

func (r *ignoreRules) evaluate(repoPath string, isDir bool) (bool, error) {
	if err := r.ctx.Err(); err != nil {
		return false, err
	}
	if r.overflow {
		return false, errIgnoreBudgetExhausted
	}
	if err := r.budget.add(len(repoPath) + 1); err != nil {
		return false, err
	}
	cacheKey := repoPath
	if isDir {
		cacheKey += "/"
	}
	if cached, ok := r.evaluateCache[cacheKey]; ok {
		return cached, nil
	}
	if strings.Count(repoPath, "/") >= maxIgnorePathSegments {
		return false, errIgnoreBudgetExhausted
	}
	ignored := false
	apply := func(patterns []ignorePattern) error {
		for _, pattern := range patterns {
			if err := r.budget.step(); err != nil {
				return err
			}
			matched, err := pattern.matchesBudgeted(repoPath, isDir, r.budget)
			if err != nil {
				return err
			}
			if matched {
				ignored = !pattern.Negate
			}
		}
		return nil
	}
	if err := apply(r.exclude); err != nil {
		return false, err
	}
	if err := apply(r.patternsForDir(".")); err != nil {
		return false, err
	}
	if r.overflow {
		return false, errIgnoreBudgetExhausted
	}
	for index := 1; index < len(repoPath); index++ {
		if repoPath[index] != '/' {
			continue
		}
		if err := apply(r.patternsForDir(repoPath[:index])); err != nil {
			return false, err
		}
		if r.overflow {
			return false, errIgnoreBudgetExhausted
		}
	}
	if err := r.ctx.Err(); err != nil {
		return false, err
	}
	r.evaluateCache[cacheKey] = ignored
	return ignored, nil
}

func (r *ignoreRules) isIgnored(repoPath string, isDir bool) (bool, error) {
	if strings.Count(repoPath, "/") >= maxIgnorePathSegments {
		return false, errIgnoreBudgetExhausted
	}
	for index := 1; index < len(repoPath); index++ {
		if repoPath[index] != '/' {
			continue
		}
		ignored, err := r.evaluate(repoPath[:index], true)
		if err != nil {
			return false, err
		}
		if ignored {
			return true, nil
		}
	}
	return r.evaluate(repoPath, isDir)
}
