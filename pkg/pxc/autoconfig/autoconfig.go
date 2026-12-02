package autoconfig

import (
	"fmt"

	mysqlcalc "github.com/Tusamarco/mysqloperatorcalculator/v2/calculator"
	v "github.com/hashicorp/go-version"
	"github.com/pkg/errors"
)

var ErrVersionUnsupported = errors.New("mysql version is out of the autoconfig supported range")

type LoadType int

const (
	LoadTypeSomeWrites LoadType = iota
	LoadTypeMostlyReads
	LoadTypeEqualReadsWrites
	LoadTypeHeavyWrites
)

type Request struct {
	Version     string
	CPUMillis   int64
	MemoryBytes int64
	LoadType    LoadType
}

// Calculate returns the mysqld options the calculator recommends for a PXC
// node, keyed by the option names it uses.
func Calculate(req Request) (map[string]string, error) {
	ver, err := parseVersion(req.Version)
	if err != nil {
		return nil, err
	}

	calcReq := mysqlcalc.ConfigurationRequest{
		DBType:         mysqlcalc.DBTypePXC,
		LoadType:       mysqlcalc.LoadType{ID: req.LoadType.calculatorID()},
		Output:         mysqlcalc.ResultOutputFormatJSON,
		MySQLVersion:   ver,
		MySQLDedicated: true,
		Dimension: mysqlcalc.Dimension{
			ID:          mysqlcalc.DimensionOpen,
			Cpu:         int(req.CPUMillis),
			MemoryBytes: float64(req.MemoryBytes),
		},
	}

	var conf mysqlcalc.Configuration
	conf.Init()

	calc := new(mysqlcalc.MySQLOperatorCalculator)
	calc.Init(calcReq, conf)
	calcErr, msg, families := calc.GetCalculate()
	if calcErr != nil {
		return nil, errors.Wrap(calcErr, "calculate mysql configuration")
	}
	if msg.Type == mysqlcalc.ErrorexecI {
		return nil, errors.Errorf("calculate mysql configuration: %s: %s", msg.Name, msg.Text)
	}
	family, ok := families[mysqlcalc.FamilyTypeMySQL]
	if !ok || len(family.Groups) == 0 {
		return nil, errors.Errorf("calculate mysql configuration: no mysql parameters returned: %s", msg.Text)
	}

	params := make(map[string]string)
	for groupName, group := range family.Groups {
		switch groupName {
		case mysqlcalc.GroupNameResources, mysqlcalc.GroupNameProbes, "readinessProbe", "livenessProbe":
			continue
		}
		for _, p := range group.Parameters {
			params[p.Name] = p.Value
		}
	}
	return params, nil
}

func (lt LoadType) calculatorID() int {
	switch lt {
	case LoadTypeMostlyReads:
		return mysqlcalc.LoadTypeMostlyReads
	case LoadTypeEqualReadsWrites:
		return mysqlcalc.LoadTypeEqualReadsWrites
	case LoadTypeHeavyWrites:
		return mysqlcalc.LoadTypeHeavyWrites
	default:
		return mysqlcalc.LoadTypeSomeWrites
	}
}

func parseVersion(s string) (mysqlcalc.Version, error) {
	parsed, err := v.NewVersion(s)
	if err != nil {
		return mysqlcalc.Version{}, errors.Wrapf(err, "parse mysql version %q", s)
	}

	minVer := toVersion(mysqlcalc.MySQLMinSupported)
	maxVer := toVersion(mysqlcalc.MySQLMaxSupported)
	core := parsed.Core()
	if core.LessThan(minVer) || core.GreaterThan(maxVer) {
		return mysqlcalc.Version{}, errors.Wrapf(ErrVersionUnsupported, "%s is outside %s..%s", s, minVer, maxVer)
	}

	seg := core.Segments()
	return mysqlcalc.Version{Major: seg[0], Minor: seg[1], Patch: seg[2]}, nil
}

func toVersion(ver mysqlcalc.Version) *v.Version {
	return v.Must(v.NewVersion(fmt.Sprintf("%d.%d.%d", ver.Major, ver.Minor, ver.Patch)))
}
