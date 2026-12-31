package main

import (
	"fmt"
	"regexp"
	"slices"
	"strconv"
)

var versionPattern = regexp.MustCompile(`^(\d+)\.(\d+)\.(\d+)(?:-nightly\.(\d{8})\.(\d+))?$`)

// parseVersion turns a T3 Code version into numbers that sort by age. A
// stable release sorts after its nightlies.
func parseVersion(version string) ([]int, error) {
	match := versionPattern.FindStringSubmatch(version)
	if match == nil {
		return nil, fmt.Errorf("%q is not a T3 Code version", version)
	}
	numbers := make([]int, 0, 6)
	for _, text := range match[1:4] {
		number, err := strconv.Atoi(text)
		if err != nil {
			return nil, err
		}
		numbers = append(numbers, number)
	}
	if match[4] == "" {
		return append(numbers, 1, 0, 0), nil
	}
	date, err := strconv.Atoi(match[4])
	if err != nil {
		return nil, err
	}
	build, err := strconv.Atoi(match[5])
	if err != nil {
		return nil, err
	}
	return append(numbers, 0, date, build), nil
}

// isOlder reports whether version a was released before version b.
func isOlder(a, b string) (bool, error) {
	first, err := parseVersion(a)
	if err != nil {
		return false, err
	}
	second, err := parseVersion(b)
	if err != nil {
		return false, err
	}
	return slices.Compare(first, second) < 0, nil
}
