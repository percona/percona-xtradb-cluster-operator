package util

import (
	"maps"
)

// MergeMaps merges multiple maps into the provided `dest` map.
// If `dest` is nil, a new map is created.
// When keys overlap across maps, the value from the last map takes precedence.
// The function returns the resulting `dest` map.
func MergeMaps(dest map[string]string, mapList ...map[string]string) map[string]string {
	if dest == nil {
		dest = make(map[string]string)
	}
	for _, m := range mapList {
		maps.Copy(dest, m)
	}
	return dest
}
