package config

import (
	"strings"
	"testing"
)

// Software and k8s config are always validated (both subsystems are always enabled).
// A missing software temp_folder must be reported.
func TestCheckConfig_ValidatesSoftwarePaths(t *testing.T) {
	restore := swapConfig(t)
	defer restore()

	fillValidK8sConfig(t)

	if err := checkCMGrasshopperConfigFile(); err == nil {
		t.Error("expected the missing software temp_folder to be reported")
	}
}

func TestCheckConfig_APIAuthValidation(t *testing.T) {
	restore := swapConfig(t)
	defer restore()

	fillValidFullConfig(t)
	CMGrasshopperConfig.CMGrasshopper.API.Username = ""
	CMGrasshopperConfig.CMGrasshopper.API.Password = ""

	err := checkCMGrasshopperConfigFile()
	if err == nil || !strings.Contains(err.Error(), "api.username") {
		t.Fatalf("expected api.username config error, got %v", err)
	}

	CMGrasshopperConfig.CMGrasshopper.API.Username = "admin"
	err = checkCMGrasshopperConfigFile()
	if err == nil || !strings.Contains(err.Error(), "api.password") {
		t.Fatalf("expected api.password config error, got %v", err)
	}

	disabled := false
	CMGrasshopperConfig.CMGrasshopper.API.Auth.Enabled = &disabled
	CMGrasshopperConfig.CMGrasshopper.API.Username = ""
	CMGrasshopperConfig.CMGrasshopper.API.Password = ""
	if err := checkCMGrasshopperConfigFile(); err != nil {
		t.Fatalf("expected opt-out when api.auth.enabled=false, got %v", err)
	}
}

func fillValidK8sConfig(t *testing.T) {
	t.Helper()

	cfg := &CMGrasshopperConfig.CMGrasshopper
	cfg.Listen.Port = "8084"
	cfg.API.Username = "admin"
	cfg.API.Password = "secret"
	cfg.Honeybee.ServerPort = "8081"
	cfg.Tumblebug.ServerPort = "1323"
	cfg.Tumblebug.Username = "tbuser"
	cfg.Tumblebug.Password = "tbpass"
	cfg.K8s.JobWorkerCount = 3
	cfg.K8s.JobLogFolder = t.TempDir()
}

func fillValidFullConfig(t *testing.T) {
	t.Helper()

	fillValidK8sConfig(t)
	cfg := &CMGrasshopperConfig.CMGrasshopper
	cfg.Software.TempFolder = t.TempDir()
	cfg.Software.LogFolder = t.TempDir()
	cfg.Ansible.PlaybookRootPath = t.TempDir()
}

func swapConfig(t *testing.T) func() {
	t.Helper()

	saved := CMGrasshopperConfig
	CMGrasshopperConfig = cmGrasshopperConfig{}

	return func() { CMGrasshopperConfig = saved }
}
