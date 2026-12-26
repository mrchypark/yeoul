package yeoul

import (
	"slices"
	"strings"
)

const (
	TagsMatchAny       = "any"
	TagsMatchAll       = "all"
	TagsMatchAnyStrict = "any_strict"
	TagsMatchAllStrict = "all_strict"
	TagsMatchExact     = "exact"
)

// normalizeTags trims, deduplicates, and sorts a tag slice deterministically.
func normalizeTags(tags []string) []string {
	if len(tags) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(tags))
	out := make([]string, 0, len(tags))
	for _, raw := range tags {
		tag := strings.TrimSpace(raw)
		if tag == "" {
			continue
		}
		if _, ok := seen[tag]; ok {
			continue
		}
		seen[tag] = struct{}{}
		out = append(out, tag)
	}
	if len(out) == 0 {
		return nil
	}
	slices.Sort(out)
	return out
}

func validateScopeTags(scope ScopeFilter) error {
	switch scope.TagsMatch {
	case "", TagsMatchAny, TagsMatchAll, TagsMatchAnyStrict, TagsMatchAllStrict, TagsMatchExact:
	default:
		return errorf(ErrInputInvalid, "unsupported tags_match mode", map[string]any{"tags_match": scope.TagsMatch}, nil)
	}
	for _, raw := range scope.Tags {
		if strings.TrimSpace(raw) == "" {
			return errorf(ErrInputInvalid, "scope.tags must not contain empty or whitespace-only entries", nil, nil)
		}
	}
	if scope.TagGroup != nil {
		return validateTagGroup(scope.TagGroup, 0)
	}
	return nil
}

func validateTagGroup(g *TagGroupFilter, depth int) error {
	if g == nil {
		return nil
	}
	if depth > 16 {
		return errorf(ErrInputInvalid, "tag_group nesting depth exceeds limit", nil, nil)
	}
	setCount := 0
	if strings.TrimSpace(g.Tag) != "" {
		setCount++
	}
	if len(g.Any) > 0 {
		setCount++
	}
	if len(g.All) > 0 {
		setCount++
	}
	if g.Not != nil {
		setCount++
	}
	if setCount != 1 {
		return errorf(ErrInputInvalid, "tag_group node must specify exactly one of tag, any, all, or not", nil, nil)
	}
	for i := range g.Any {
		if err := validateTagGroup(&g.Any[i], depth+1); err != nil {
			return err
		}
	}
	for i := range g.All {
		if err := validateTagGroup(&g.All[i], depth+1); err != nil {
			return err
		}
	}
	if g.Not != nil {
		if err := validateTagGroup(g.Not, depth+1); err != nil {
			return err
		}
	}
	return nil
}

func matchesScopeTags(recordTags []string, scope ScopeFilter) bool {
	if len(normalizeTags(scope.Tags)) > 0 || scope.TagsMatch == TagsMatchExact {
		if !matchesFlatTags(recordTags, scope.Tags, scope.TagsMatch) {
			return false
		}
	}
	if scope.TagGroup != nil {
		if !matchesTagGroup(recordTags, scope.TagGroup) {
			return false
		}
	}
	return true
}

func matchesFlatTags(recordTags, filterTags []string, matchMode string) bool {
	mode := matchMode
	if mode == "" {
		mode = TagsMatchAny
	}
	rec := normalizeTags(recordTags)
	flt := normalizeTags(filterTags)

	switch mode {
	case TagsMatchExact:
		return slices.Equal(rec, flt)
	case TagsMatchAny:
		if len(rec) == 0 {
			return true
		}
		for _, t := range flt {
			if slices.Contains(rec, t) {
				return true
			}
		}
		return false
	case TagsMatchAnyStrict:
		if len(rec) == 0 {
			return false
		}
		for _, t := range flt {
			if slices.Contains(rec, t) {
				return true
			}
		}
		return false
	case TagsMatchAll:
		if len(rec) == 0 {
			return true
		}
		for _, t := range flt {
			if !slices.Contains(rec, t) {
				return false
			}
		}
		return true
	case TagsMatchAllStrict:
		if len(rec) == 0 {
			return false
		}
		for _, t := range flt {
			if !slices.Contains(rec, t) {
				return false
			}
		}
		return true
	default:
		return false
	}
}

func matchesTagGroup(recordTags []string, g *TagGroupFilter) bool {
	if g == nil {
		return true
	}
	if tag := strings.TrimSpace(g.Tag); tag != "" {
		for _, rt := range recordTags {
			if strings.TrimSpace(rt) == tag {
				return true
			}
		}
		return false
	}
	if len(g.Any) > 0 {
		for i := range g.Any {
			if matchesTagGroup(recordTags, &g.Any[i]) {
				return true
			}
		}
		return false
	}
	if len(g.All) > 0 {
		for i := range g.All {
			if !matchesTagGroup(recordTags, &g.All[i]) {
				return false
			}
		}
		return true
	}
	if g.Not != nil {
		return !matchesTagGroup(recordTags, g.Not)
	}
	return true
}
