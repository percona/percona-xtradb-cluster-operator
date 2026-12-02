package config

import (
	"strconv"

	"github.com/pkg/errors"
	"k8s.io/apimachinery/pkg/api/resource"

	api "github.com/percona/percona-xtradb-cluster-operator/pkg/apis/pxc/v1"
	"github.com/percona/percona-xtradb-cluster-operator/pkg/pxc/autoconfig"
)

var ErrInsufficientStorage = errors.New("data volume is too small for the calculated configuration")

const maxPreallocatedPercent = 25

type AutoConfigRequest struct {
	Version  string
	CPU      *resource.Quantity
	Memory   *resource.Quantity
	Storage  int64
	LoadType api.AutoConfigLoadType
	User     MySQLdConfig
}

// AutoConfigParams calculates the mysqld options for a PXC node.
func AutoConfigParams(req AutoConfigRequest) (MySQLdConfig, error) {
	if req.CPU == nil || req.CPU.Sign() <= 0 {
		return nil, errors.New("cpu is required for autoconfig")
	}
	if req.Memory == nil || req.Memory.Sign() <= 0 {
		return nil, errors.New("memory is required for autoconfig")
	}

	calculated, err := autoconfig.Calculate(autoconfig.Request{
		Version:     req.Version,
		CPUMillis:   req.CPU.MilliValue(),
		MemoryBytes: req.Memory.Value(),
		LoadType:    loadType(req.LoadType),
	})
	if err != nil {
		return nil, err
	}

	params := make(MySQLdConfig)
	for name, value := range calculated {
		name = NormalizeOptionName(name)
		if req.User.HasVariable(name) {
			continue
		}
		params[name] = value
	}

	if err := checkPreallocatedFits(req.Storage, params); err != nil {
		return nil, err
	}

	return params, nil
}

func loadType(lt api.AutoConfigLoadType) autoconfig.LoadType {
	switch lt {
	case api.AutoConfigLoadTypeMostlyReads:
		return autoconfig.LoadTypeMostlyReads
	case api.AutoConfigLoadTypeEqualReadsWrites:
		return autoconfig.LoadTypeEqualReadsWrites
	case api.AutoConfigLoadTypeHeavyWrites:
		return autoconfig.LoadTypeHeavyWrites
	default:
		return autoconfig.LoadTypeSomeWrites
	}
}

func checkPreallocatedFits(storage int64, params MySQLdConfig) error {
	if storage == 0 {
		return nil
	}

	redo, err := redoLogBytes(params)
	if err != nil {
		return err
	}
	gcache, err := intOption(parseProviderOptions(params[ProviderOptionsVariable]), "gcache.size")
	if err != nil {
		return err
	}

	needed := redo + gcache
	if needed <= storage*maxPreallocatedPercent/100 {
		return nil
	}

	return errors.Wrapf(ErrInsufficientStorage,
		"the calculated redo log and gcache need %d bytes, more than %d%% of the %d byte data volume; "+
			"give pxc.volumeSpec.persistentVolumeClaim at least %d bytes, or lower the memory in pxc.resources",
		needed, maxPreallocatedPercent, storage, needed*100/maxPreallocatedPercent)
}

func redoLogBytes(params MySQLdConfig) (int64, error) {
	capacity, err := intOption(params, "innodb_redo_log_capacity")
	if err != nil || capacity > 0 {
		return capacity, err
	}

	size, err := intOption(params, "innodb_log_file_size")
	if err != nil {
		return 0, err
	}
	files, err := intOption(params, "innodb_log_files_in_group")
	if err != nil {
		return 0, err
	}
	return size * max(files, 1), nil
}

func intOption(params map[string]string, name string) (int64, error) {
	value, ok := params[name]
	if !ok {
		return 0, nil
	}
	n, err := strconv.ParseInt(value, 10, 64)
	if err != nil {
		return 0, errors.Wrapf(err, "parse %s value %q", name, value)
	}
	return n, nil
}
