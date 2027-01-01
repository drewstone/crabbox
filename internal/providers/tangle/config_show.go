package tangle

import (
	"strconv"

	core "github.com/openclaw/crabbox/internal/cli"
)

func (Provider) ConfigShowSection(cfg core.Config) core.ProviderConfigShowSection {
	c := cfg.Tangle
	apiURL := core.ConfigShowURL(c.APIURL)
	auth := core.ConfigShowSecretState(c.APIKey)
	return core.ProviderConfigShowSection{
		JSONKey: "tangle", TextLabel: "tangle", Providers: []string{"tangle"},
		Fields: []core.ProviderConfigShowField{
			{JSONName: "apiUrl", JSONValue: apiURL, TextName: "api_url", TextValue: core.Blank(apiURL, "-")},
			{JSONName: "workdir", JSONValue: c.Workdir, TextName: "workdir", TextValue: core.Blank(c.Workdir, "-")},
			{JSONName: "runtime", JSONValue: c.Runtime, TextName: "runtime", TextValue: core.Blank(c.Runtime, "-")},
			{JSONName: "cpuCores", JSONValue: c.CPUCores, TextName: "cpu_cores", TextValue: strconv.FormatFloat(c.CPUCores, 'f', -1, 64)},
			{JSONName: "memoryMB", JSONValue: c.MemoryMB, TextName: "memory_mb", TextValue: strconv.Itoa(c.MemoryMB)},
			{JSONName: "diskGB", JSONValue: c.DiskGB, TextName: "disk_gb", TextValue: strconv.Itoa(c.DiskGB)},
			{JSONName: "auth", JSONValue: auth, TextName: "auth", TextValue: auth},
		},
	}
}
