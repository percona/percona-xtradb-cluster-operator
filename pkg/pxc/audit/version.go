package audit

import (
	v "github.com/hashicorp/go-version"
	"github.com/pkg/errors"
)

const (
	MinVersion80 = "8.0.45"
	MinVersion84 = "8.4.8"
)

func VersionSupported(pxcVersion string) (bool, error) {
	ver, err := v.NewVersion(pxcVersion)
	if err != nil {
		return false, errors.Wrap(err, "parse PXC version")
	}
	ver = ver.Core()

	for _, series := range []string{
		">= " + MinVersion80 + ", < 8.1.0",
		">= " + MinVersion84 + ", < 8.5.0",
	} {
		if v.MustConstraints(v.NewConstraint(series)).Check(ver) {
			return true, nil
		}
	}
	return false, nil
}
