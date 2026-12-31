package dockerignore

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/moby/patternmatcher/ignorefile"

	tiltDockerignore "github.com/tilt-dev/dockerignore"
	"github.com/tilt-dev/tilt/internal/ospath"
)

type dockerPathMatcher struct {
	repoRoot string
	matcher  *tiltDockerignore.PatternMatcher
}

func (i dockerPathMatcher) Matches(f string) (bool, error) {
	if !filepath.IsAbs(f) {
		f = filepath.Join(i.repoRoot, f)
	}
	return i.matcher.Matches(f)
}

func (i dockerPathMatcher) MatchesEntireDir(f string) (bool, error) {
	matches, err := i.Matches(f)
	if !matches || err != nil {
		return matches, err
	}

	// We match the dir, but we might exclude files underneath it.
	if i.matcher.Exclusions() {
		otherPatternChars := "?["
		if filepath.Separator != '\\' {
			otherPatternChars += "\\"
		}
		var matchedGlobPrefix, ambiguousNegation bool
		for _, pattern := range i.matcher.Patterns() {
			if !pattern.Exclusion() {
				continue
			}

			// An exclusion pattern handles the case where the user
			// does something like:
			//
			// *
			// !path/to/include
			// !pkg/**/*.go
			//
			// where they ignore all files and select the files
			// they want to exclude.
			//
			// Because MatchesEntireDir is an optimization, we err
			// on the side of crawling too much.
			patternString := pattern.String()

			// Handle the case where the pattern matches a subfile of the
			// current directory.
			if ospath.IsChild(f, patternString) {
				// Found an exclusion match -- we don't match this whole dir
				return false, nil
			}

			// Handle the case where the pattern has a glob that matches
			// arbitrary files, and the glob could match a subfile of
			// the current directory.
			prefix := definitePatternPrefix(patternString)
			rel, ok := "", false
			if prefix != patternString {
				rel, ok = ospath.Child(prefix, f)
			}
			if ok {
				matchedGlobPrefix = true
				glob := filepath.Base(patternString)
				if rel == "." || filepath.Dir(patternString) != prefix ||
					strings.ContainsAny(prefix, otherPatternChars) ||
					strings.Contains(glob, "**") || strings.ContainsAny(glob, `[]\`) {
					return false, nil
				}
				first, _, _ := strings.Cut(rel, string(filepath.Separator))
				if !utf8.ValidString(glob) || !utf8.ValidString(first) {
					return false, nil
				}
				if matches, err := filepath.Match(glob, first); matches || err != nil {
					return false, nil
				}
				continue
			}

			if !utf8.ValidString(patternString) {
				ambiguousNegation = true
			}
			if first := strings.IndexAny(patternString, otherPatternChars); first != -1 &&
				ospath.IsChild(filepath.Dir(patternString[:first]), f) {
				ambiguousNegation = true
			}
		}
		// The matcher reads invalid UTF-8 as U+FFFD, so the prefix checks can't rule out such a path.
		if !utf8.ValidString(f) {
			ambiguousNegation = true
		}
		// Refine directories already kept by a star prefix only when every negation rules them out.
		return !matchedGlobPrefix || !ambiguousNegation, nil
	}
	return true, nil
}

// Truncate the pattern to just the prefxi that's a concrete directory.
func definitePatternPrefix(p string) string {
	if !strings.Contains(p, "*") {
		return p
	}
	parts := strings.Split(p, string(filepath.Separator))
	for i, part := range parts {
		if strings.Contains(part, "*") {
			if i == 0 {
				return "."
			}
			return strings.Join(parts[0:i], string(filepath.Separator))
		}
	}
	return p
}

func NewDockerIgnoreTester(repoRoot string) (*dockerPathMatcher, error) {
	absRoot, err := filepath.Abs(repoRoot)
	if err != nil {
		return nil, err
	}

	patterns, err := readDockerignorePatterns(absRoot)
	if err != nil {
		return nil, err
	}

	return NewDockerPatternMatcher(absRoot, patterns)
}

// Make all the patterns use absolute paths.
func absPatterns(absRoot string, patterns []string) []string {
	absPatterns := make([]string, 0, len(patterns))
	for _, p := range patterns {
		// The pattern parsing here is loosely adapted from fileutils' NewPatternMatcher
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		p = filepath.Clean(p)

		pPath := p
		isExclusion := false
		if p[0] == '!' {
			pPath = p[1:]
			isExclusion = true
		}

		if !filepath.IsAbs(pPath) {
			pPath = filepath.Join(absRoot, pPath)
		}
		absPattern := pPath
		if isExclusion {
			absPattern = fmt.Sprintf("!%s", pPath)
		}
		absPatterns = append(absPatterns, absPattern)
	}
	return absPatterns
}

func NewDockerPatternMatcher(repoRoot string, patterns []string) (*dockerPathMatcher, error) {
	absRoot, err := filepath.Abs(repoRoot)
	if err != nil {
		return nil, err
	}

	pm, err := tiltDockerignore.NewPatternMatcher(absPatterns(absRoot, patterns))
	if err != nil {
		return nil, err
	}

	return &dockerPathMatcher{
		repoRoot: absRoot,
		matcher:  pm,
	}, nil
}

func readDockerignorePatterns(repoRoot string) ([]string, error) {
	var excludes []string

	f, err := os.Open(filepath.Join(repoRoot, ".dockerignore"))
	switch {
	case os.IsNotExist(err):
		return excludes, nil
	case err != nil:
		return nil, err
	}
	defer func() { _ = f.Close() }()

	return ignorefile.ReadAll(f)
}

func DockerIgnoreTesterFromContents(repoRoot string, contents string) (*dockerPathMatcher, error) {
	patterns, err := ignorefile.ReadAll(strings.NewReader(contents))
	if err != nil {
		return nil, err
	}

	return NewDockerPatternMatcher(repoRoot, patterns)
}
