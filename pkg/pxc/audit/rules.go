package audit

import (
	"bytes"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/pkg/errors"

	api "github.com/percona/percona-xtradb-cluster-operator/pkg/apis/pxc/v1"
)

const (
	FilterPrefix      = "percona_operator_audit_"
	DefaultFilterName = FilterPrefix + "default_v1"
	DefaultUser       = "%"
	SourceSpec        = "spec"
	SourceDefault     = "default"
)

//go:embed default_filter.json
var defaultFilter []byte

type Rule struct {
	User       string
	Filter     string
	Definition string
}

type DefinitionError struct {
	Entry string
	Err   error
}

func (e *DefinitionError) Error() string {
	return fmt.Sprintf("auditLog.%s: %v", e.Entry, e.Err)
}

func (e *DefinitionError) Unwrap() error {
	return e.Err
}

func WantedRules(spec *api.AuditLogSpec) ([]Rule, error) {
	defaultRule, err := defaultUserRule(spec.Filter)
	if err != nil {
		return nil, err
	}

	userRules := make([]Rule, 0, len(spec.UserFilters))
	seen := make(map[string]string, len(spec.UserFilters))
	for _, uf := range spec.UserFilters {
		if other, ok := seen[strings.ToLower(uf.User)]; ok {
			return nil, &DefinitionError{
				Entry: fmt.Sprintf("userFilters[%s]", uf.User),
				Err:   errors.Errorf("differs from userFilters[%s] only by letter case, the server keeps one rule for both", other),
			}
		}
		seen[strings.ToLower(uf.User)] = uf.User

		definition, err := compact(uf.Filter)
		if err != nil {
			return nil, &DefinitionError{Entry: fmt.Sprintf("userFilters[%s]", uf.User), Err: err}
		}
		userRules = append(userRules, Rule{User: uf.User, Filter: filterNameOfCompacted(definition), Definition: definition})
	}
	sort.Slice(userRules, func(i, j int) bool { return userRules[i].User < userRules[j].User })

	return append([]Rule{defaultRule}, userRules...), nil
}

func defaultUserRule(filter string) (Rule, error) {
	if strings.TrimSpace(filter) == "" {
		definition, err := compact(string(defaultFilter))
		if err != nil {
			return Rule{}, errors.Wrap(err, "built-in default filter")
		}
		return Rule{User: DefaultUser, Filter: DefaultFilterName, Definition: definition}, nil
	}

	definition, err := compact(filter)
	if err != nil {
		return Rule{}, &DefinitionError{Entry: "filter", Err: err}
	}
	return Rule{User: DefaultUser, Filter: filterNameOfCompacted(definition), Definition: definition}, nil
}

func filterNameOfCompacted(definition string) string {
	sum := sha256.Sum256([]byte(definition))
	return FilterPrefix + hex.EncodeToString(sum[:])[:8]
}

func RulesHash(rules []Rule) string {
	h := sha256.New()
	for _, r := range rules {
		fmt.Fprintf(h, "%s\x00%s\x00%s\n", r.User, r.Filter, r.Definition)
	}
	return hex.EncodeToString(h.Sum(nil))[:16]
}

func IsOperatorFilter(name string) bool {
	return strings.HasPrefix(name, FilterPrefix)
}

func compact(definition string) (string, error) {
	var buf bytes.Buffer
	if err := json.Compact(&buf, []byte(definition)); err != nil {
		return "", errors.Wrap(err, "not valid JSON")
	}
	return buf.String(), nil
}
