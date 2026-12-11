package docker

import (
	"encoding/json"
	"strings"
)

// Filters is the filters query parameter that list endpoints take, in either
// of the forms that the Docker API accepts.
type Filters map[string]map[string]bool

func (f *Filters) UnmarshalJSON(b []byte) error {
	m := map[string]map[string]bool{}
	if err := json.Unmarshal(b, &m); err == nil {
		*f = m
		return nil
	}
	var legacy map[string][]string
	if err := json.Unmarshal(b, &legacy); err != nil {
		return err
	}
	m = map[string]map[string]bool{}
	for k, vs := range legacy {
		m[k] = map[string]bool{}
		for _, v := range vs {
			m[k][v] = true
		}
	}
	*f = m
	return nil
}

// Get returns the values of the given filter.
func (f Filters) Get(key string) []string {
	var vs []string
	for v := range f[key] {
		vs = append(vs, v)
	}
	return vs
}

// MatchKV reports whether a map of labels matches every "key" or "key=value"
// in the given filter.
func (f Filters) MatchKV(key string, labels map[string]string) bool {
	for v := range f[key] {
		k, val, hasVal := strings.Cut(v, "=")
		got, ok := labels[k]
		if !ok || (hasVal && got != val) {
			return false
		}
	}
	return true
}
