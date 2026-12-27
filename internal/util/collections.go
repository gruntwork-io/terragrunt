package util

import (
	"cmp"
	"regexp"
	"slices"
	"strings"
)

// MatchesAny reports whether s matches any of the regular expressions in regExps.
//
// Returns an error when a pattern before the first match fails to compile.
func MatchesAny(regExps []string, s string) (bool, error) {
	for _, item := range regExps {
		matched, err := regexp.MatchString(item, s)
		if err != nil {
			return false, err
		}

		if matched {
			return true, nil
		}
	}

	return false, nil
}

// ListContainsSublist returns true if an instance of the sublist can be found in the given list
func ListContainsSublist[S ~[]E, E comparable](list, sublist S) bool {
	// A list cannot contain an empty sublist
	if len(sublist) == 0 {
		return false
	}

	if len(sublist) > len(list) {
		return false
	}

	for i := 0; len(list[i:]) >= len(sublist); i++ {
		if slices.Equal(list[i:i+len(sublist)], sublist) {
			return true
		}
	}

	return false
}

// ListHasPrefix returns true if list starts with the given prefix list
func ListHasPrefix[S ~[]E, E comparable](list, prefix S) bool {
	if len(prefix) == 0 {
		return false
	}

	if len(prefix) > len(list) {
		return false
	}

	return slices.Equal(list[:len(prefix)], prefix)
}

// RemoveDuplicates returns a new slice with duplicates removed.
// Note: This function sorts the result, so original order is not preserved.
func RemoveDuplicates[S ~[]E, E cmp.Ordered](list S) S {
	result := slices.Clone(list)
	slices.Sort(result)

	return slices.Compact(result)
}

// MergeSlices combines multiple slices and removes duplicates.
// Note: This function sorts the result, so original order is not preserved.
func MergeSlices[S ~[]E, E cmp.Ordered](slicesToMerge ...S) S {
	result := slices.Concat(slicesToMerge...)
	if result == nil {
		return S{}
	}

	slices.Sort(result)

	return slices.Compact(result)
}

// RemoveDuplicatesKeepLast returns a new slice with duplicates removed, keeping the last occurrence.
// Unlike RemoveDuplicates, this preserves the relative order of elements.
func RemoveDuplicatesKeepLast[S ~[]E, E comparable](list S) S {
	seen := make(map[E]int, len(list))
	result := make(S, 0, len(list))

	for _, item := range list {
		if idx, exists := seen[item]; exists {
			// Remove the previous occurrence
			result = slices.Delete(result, idx, idx+1)
			// Update indices for items that were shifted
			for k, v := range seen {
				if v > idx {
					seen[k] = v - 1
				}
			}
		}

		seen[item] = len(result)
		result = append(result, item)
	}

	return result
}

// FirstNonEmpty returns the first non-empty/non-zero element from the slice, or the zero value if none found.
func FirstNonEmpty[S ~[]E, E comparable](list S) E {
	var empty E
	for _, item := range list {
		if item != empty {
			return item
		}
	}

	return empty
}

type urlQueryState uint8

const (
	urlOutsideQuery urlQueryState = iota
	urlInQueryKey
	urlInQueryVal
	urlInFragment
)

// SplitUrls slices s into all substrings separated by sep and returns a slice of
// the substrings between those separators.
// When sep is "=", "=" signs that separate a URL query parameter key from its value
// (e.g. `git::https://github.com/org/repo.git?depth=1&ref=v1.0.0=/local/path`) are preserved
// rather than treated as separators.
func SplitUrls(s, sep string) []string {
	if sep != "=" {
		return strings.Split(s, sep)
	}

	var (
		urls   []string
		start  int
		state  urlQueryState
		hasKey bool
	)

	for i := range len(s) {
		ch := s[i]

		switch state {
		case urlOutsideQuery:
			switch ch {
			case '=':
				urls = append(urls, s[start:i])
				start = i + 1
			case '?':
				state = urlInQueryKey
				hasKey = false
			case '#':
				state = urlInFragment
			}
		case urlInQueryKey:
			switch ch {
			case '=':
				if hasKey {
					state = urlInQueryVal
				} else {
					urls = append(urls, s[start:i])
					start = i + 1
					state = urlOutsideQuery
				}
			case '&':
				hasKey = false
			case '#':
				state = urlInFragment
			case ' ', '\t', '\n', '\r':
				state = urlOutsideQuery
			default:
				hasKey = true
			}
		case urlInQueryVal:
			switch ch {
			case '=':
				urls = append(urls, s[start:i])
				start = i + 1
				state = urlOutsideQuery
			case '&':
				state = urlInQueryKey
				hasKey = false
			case '#':
				state = urlInFragment
			case ' ', '\t', '\n', '\r':
				state = urlOutsideQuery
			}
		case urlInFragment:
			switch ch {
			case '=':
				urls = append(urls, s[start:i])
				start = i + 1
				state = urlOutsideQuery
			case ' ', '\t', '\n', '\r':
				state = urlOutsideQuery
			}
		}
	}

	return append(urls, s[start:])
}

// MergeNamed overrides base entries with same-name override entries, preserving base order and appending new override entries last.
// Override entries that share a name, such as the elements of one expanded block, all replace the base entries of that name, in override order.
// The name func returns an empty string for entries to leave untouched (e.g. a nil pointer), which are never indexed or overridden.
func MergeNamed[T any](base, override []T, name func(T) string) []T {
	overrideByName := make(map[string][]T, len(override))
	order := make([]string, 0, len(override))

	for _, item := range override {
		key := name(item)
		if key == "" {
			continue
		}

		if _, seen := overrideByName[key]; !seen {
			order = append(order, key)
		}

		overrideByName[key] = append(overrideByName[key], item)
	}

	result := make([]T, 0, len(base)+len(override))
	consumed := make(map[string]struct{}, len(override))

	for _, item := range base {
		key := name(item)

		replacements, matched := overrideByName[key]
		if key == "" || !matched {
			result = append(result, item)
			continue
		}

		// Drop later same-name base entries once the override has replaced the first match.
		if _, used := consumed[key]; used {
			continue
		}

		result = append(result, replacements...)
		consumed[key] = struct{}{}
	}

	for _, key := range order {
		if _, used := consumed[key]; used {
			continue
		}

		result = append(result, overrideByName[key]...)
	}

	return result
}
