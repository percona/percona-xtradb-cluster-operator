package config

import (
	"encoding/json"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/go-ini/ini"
	"github.com/pkg/errors"
	"k8s.io/apimachinery/pkg/api/resource"
)

const (
	ProviderOptionsVariable = "wsrep_provider_options"
	OtherGroupsKey          = "[other-groups]"

	loosePrefix = "loose_"
)

type MySQLdConfig map[string]string

func ParseMySQLd(parts ...string) (MySQLdConfig, error) {
	result := make(MySQLdConfig)
	other := make(map[string]string)
	for _, part := range parts {
		if strings.TrimSpace(part) == "" {
			continue
		}

		f, err := ini.LoadSources(ini.LoadOptions{
			AllowBooleanKeys:        true,
			IgnoreInlineComment:     true,
			PreserveSurroundedQuote: true,
		}, []byte(withMySQLdSection(part)))
		if err != nil {
			return nil, errors.Wrap(err, "load configuration")
		}

		for _, section := range f.Sections() {
			switch {
			case section.Name() == "mysqld" || section.Name() == "server":
				for _, k := range section.Keys() {
					if strings.HasPrefix(k.Name(), "!") {
						continue
					}
					name := NormalizeOptionName(k.Name())
					delete(result, loosePrefix+VariableName(name))
					delete(result, VariableName(name))
					result[name] = optionValue(k.Value())
				}
			case serverGroup(section.Name()):
				for _, k := range section.Keys() {
					other[section.Name()+"/"+NormalizeOptionName(k.Name())] = optionValue(k.Value())
				}
			}
		}
	}

	if len(other) > 0 {
		data, err := json.Marshal(other)
		if err != nil {
			return nil, errors.Wrap(err, "marshal other option groups")
		}
		result[OtherGroupsKey] = string(data)
	}
	return result, nil
}

func serverGroup(name string) bool {
	switch name {
	case "sst", "galera":
		return true
	}
	return strings.HasPrefix(name, "mysqld") || strings.HasPrefix(name, "xtrabackup")
}

// as mysqld: ';' is part of the value, '#' starts a comment outside quotes
func optionValue(raw string) string {
	raw = strings.TrimSpace(stripComment(raw))
	if len(raw) > 1 && (raw[0] == '"' || raw[0] == '\'') && raw[len(raw)-1] == raw[0] {
		raw = raw[1 : len(raw)-1]
	}
	return unescapeOption(raw)
}

func stripComment(raw string) string {
	var quote byte
	escaped := false
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		switch {
		case (c == '"' || c == '\'') && !escaped:
			if quote == 0 {
				quote = c
			} else if quote == c {
				quote = 0
			}
		case c == '#' && quote == 0:
			return raw[:i]
		}
		escaped = quote != 0 && c == '\\' && !escaped
	}
	return raw
}

var optionEscapes = map[byte]byte{'n': '\n', 't': '\t', 'r': '\r', 'b': '\b', 's': ' ', '"': '"', '\'': '\'', '\\': '\\'}

func unescapeOption(value string) string {
	if !strings.Contains(value, `\`) {
		return value
	}
	var b strings.Builder
	b.Grow(len(value))
	for i := 0; i < len(value); i++ {
		if value[i] == '\\' && i < len(value)-1 {
			i++
			if c, ok := optionEscapes[value[i]]; ok {
				b.WriteByte(c)
				continue
			}
			b.WriteByte('\\')
		}
		b.WriteByte(value[i])
	}
	return b.String()
}

func ParseMySQLdJSON(data string) (MySQLdConfig, error) {
	result := make(MySQLdConfig)
	if err := json.Unmarshal([]byte(data), &result); err != nil {
		return nil, errors.Wrap(err, "unmarshal configuration")
	}
	return result, nil
}

func (c MySQLdConfig) JSON() (string, error) {
	data, err := json.Marshal(c)
	if err != nil {
		return "", errors.Wrap(err, "marshal configuration")
	}
	return string(data), nil
}

// Sets reports whether the configuration sets the option in [mysqld], [server]
// or a versioned [mysqld-*] group, with or without the loose_ prefix
func (c MySQLdConfig) Sets(name string) bool {
	name = VariableName(NormalizeOptionName(name))
	if _, ok := c[name]; ok {
		return true
	}
	if _, ok := c[loosePrefix+name]; ok {
		return true
	}

	data, ok := c[OtherGroupsKey]
	if !ok {
		return false
	}
	other := make(map[string]string)
	if err := json.Unmarshal([]byte(data), &other); err != nil {
		return false
	}
	for key := range other {
		group, option, _ := strings.Cut(key, "/")
		if strings.HasPrefix(group, "mysqld-") && VariableName(option) == name {
			return true
		}
	}
	return false
}

func (c MySQLdConfig) Diff(prev MySQLdConfig) (changed, removed []string) {
	for name, value := range c {
		if old, ok := prev[name]; !ok || old != value {
			if name == OtherGroupsKey {
				removed = append(removed, name)
				continue
			}
			changed = append(changed, name)
		}
	}
	for name, old := range prev {
		value, ok := c[name]
		if !ok {
			removed = append(removed, name)
			continue
		}
		// a SET leaves dropped provider options at their old value
		if VariableName(name) == ProviderOptionsVariable {
			removed = append(removed, droppedProviderOptions(name, old, value)...)
		}
	}
	slices.Sort(changed)
	slices.Sort(removed)
	return changed, removed
}

func droppedProviderOptions(name, prev, current string) []string {
	keep := parseProviderOptions(current)
	var dropped []string
	for opt := range parseProviderOptions(prev) {
		if _, ok := keep[opt]; !ok {
			dropped = append(dropped, name+"/"+opt)
		}
	}
	return dropped
}

func (c MySQLdConfig) String() string {
	var b strings.Builder
	for _, name := range slices.Sorted(maps.Keys(c)) {
		b.WriteString("\n")
		b.WriteString(name)
		b.WriteString("=")
		b.WriteString(c[name])
	}
	return b.String()
}

func NormalizeOptionName(name string) string {
	return strings.ReplaceAll(strings.TrimSpace(name), "-", "_")
}

// IsLooseOption reports whether the option has the loose_ or loose- prefix.
func IsLooseOption(name string) bool {
	return strings.HasPrefix(NormalizeOptionName(name), loosePrefix)
}

// VariableName returns the server variable an option sets: the name with
// dashes turned into underscores and the loose_ or loose- prefix removed.
func VariableName(name string) string {
	return strings.TrimPrefix(NormalizeOptionName(name), loosePrefix)
}

func withMySQLdSection(part string) string {
	for line := range strings.SplitSeq(part, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		if strings.HasPrefix(line, "[") {
			return part
		}
		break
	}
	return "[mysqld]\n" + part
}

func CanonicalValue(value string) string {
	value = strings.TrimSpace(value)

	if _, err := strconv.ParseFloat(value, 64); err == nil {
		return value
	}

	if expanded, ok := expandByteSuffix(value); ok {
		return expanded
	}

	if b, ok := canonicalBool(value); ok {
		return b
	}

	return value
}

func ValueMatches(name, current, configured string) bool {
	if VariableName(NormalizeOptionName(name)) == ProviderOptionsVariable {
		return providerOptionsMatch(current, configured)
	}
	return scalarMatches(current, configured)
}

func scalarMatches(current, configured string) bool {
	if CanonicalValue(current) == CanonicalValue(configured) {
		return true
	}

	c, cok := canonicalBool(current)
	f, fok := canonicalBool(configured)
	return cok && fok && c == f
}

func providerOptionsMatch(current, configured string) bool {
	have := parseProviderOptions(current)
	for name, want := range parseProviderOptions(configured) {
		got, ok := have[name]
		if !ok || !scalarMatches(got, want) {
			return false
		}
	}
	return true
}

func parseProviderOptions(value string) map[string]string {
	result := make(map[string]string)
	for opt := range strings.SplitSeq(strings.Trim(strings.TrimSpace(value), `"'`), ";") {
		name, val, ok := strings.Cut(opt, "=")
		if !ok {
			continue
		}
		result[strings.TrimSpace(name)] = strings.TrimSpace(val)
	}
	return result
}

func canonicalBool(value string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "on", "true", "1":
		return "ON", true
	case "off", "false", "0":
		return "OFF", true
	}
	return "", false
}

func expandByteSuffix(value string) (string, bool) {
	// Quantity parses a bare "Gi" as zero
	if value == "" || value[0] < '0' || value[0] > '9' {
		return "", false
	}

	q, err := resource.ParseQuantity(strings.ToUpper(value) + "i")
	if err != nil {
		return "", false
	}

	return strconv.FormatInt(q.Value(), 10), true
}
