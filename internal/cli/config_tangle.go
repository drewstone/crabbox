package cli

//go:generate go run ../../scripts/configgen -source config_tangle.go -output config_tangle_generated.go -type TangleConfig -provider tangle

// TangleConfig owns mechanical inputs; provider validation remains separate.
type TangleConfig struct {
	APIKey   string  `env:"CRABBOX_TANGLE_API_KEY" envAlias:"TANGLE_API_KEY" sources:"env"`
	APIURL   string  `config:"apiUrl" env:"CRABBOX_TANGLE_API_URL" envAlias:"TANGLE_BASE_URL" flag:"tangle-api-url" sources:"user,env,flag" help:"Tangle Sandbox API URL" default:"https://sandbox.tangle.tools" fileIgnoreEmpty:"true" fileStorage:"value"`
	Workdir  string  `config:"workdir" env:"CRABBOX_TANGLE_WORKDIR" flag:"tangle-workdir" sources:"user,repo,env,flag" help:"Tangle sandbox workdir relative to /home/agent" default:"crabbox" fileIgnoreEmpty:"true" fileStorage:"value"`
	Runtime  string  `config:"runtime" env:"CRABBOX_TANGLE_RUNTIME" flag:"tangle-runtime" sources:"user,repo,env,flag" help:"Tangle sandbox runtime: docker or firecracker" fileIgnoreEmpty:"true" fileStorage:"value"`
	CPUCores float64 `config:"cpuCores" env:"CRABBOX_TANGLE_CPU_CORES" flag:"tangle-cpu-cores" sources:"user,repo,env,flag" help:"Tangle sandbox CPU cores" fileFloat:"positive" fileStorage:"value"`
	MemoryMB int     `config:"memoryMB" env:"CRABBOX_TANGLE_MEMORY_MB" flag:"tangle-memory-mb" sources:"user,repo,env,flag" help:"Tangle sandbox memory in MiB" nonnegative:"true" fileInt:"positive" envInt:"fallback" fileStorage:"value"`
	DiskGB   int     `config:"diskGB" env:"CRABBOX_TANGLE_DISK_GB" flag:"tangle-disk-gb" sources:"user,repo,env,flag" help:"Tangle sandbox disk in GiB" nonnegative:"true" fileInt:"positive" envInt:"fallback" fileStorage:"value"`
}
