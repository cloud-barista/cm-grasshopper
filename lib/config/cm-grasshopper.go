package config

import (
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/cloud-barista/cm-grasshopper/common"
	"github.com/jollaman999/utils/fileutil"
	"gopkg.in/yaml.v3"
)

type cmGrasshopperConfig struct {
	CMGrasshopper struct {
		Listen struct {
			Port string `yaml:"port"`
		} `yaml:"listen"`
		API struct {
			Auth struct {
				Enabled *bool `yaml:"enabled"`
			} `yaml:"auth"`
			Username string `yaml:"username"`
			Password string `yaml:"password"`
		} `yaml:"api"`
		Software struct {
			TempFolder string `yaml:"temp_folder"`
			LogFolder  string `yaml:"log_folder"`
		} `yaml:"software"`
		Ansible struct {
			PlaybookRootPath string `yaml:"playbook_root_path"`
		} `yaml:"ansible"`
		Honeybee struct {
			ServerAddress string `yaml:"server_address"`
			ServerPort    string `yaml:"server_port"`
			Username      string `yaml:"username"`
			Password      string `yaml:"password"`
		} `yaml:"honeybee"`
		Tumblebug struct {
			ServerAddress string `yaml:"server_address"`
			ServerPort    string `yaml:"server_port"`
			Username      string `yaml:"username"`
			Password      string `yaml:"password"`
		} `yaml:"tumblebug"`
		K8s struct {
			JobWorkerCount    int    `yaml:"job_worker_count"`
			JobLogFolder      string `yaml:"job_log_folder"`
			InstallTimeoutMin int    `yaml:"install_timeout_minute"`
			BackupTimeoutMin  int    `yaml:"backup_timeout_minute"`
			RestoreTimeoutMin int    `yaml:"restore_timeout_minute"`
		} `yaml:"k8s"`
	} `yaml:"cm-grasshopper"`
}

var CMGrasshopperConfig cmGrasshopperConfig
var cmGrasshopperConfigFile = "cm-grasshopper.yaml"

// IsAPIAuthEnabled reports whether REST API Basic Auth is enabled (defaults to true when unset).
func IsAPIAuthEnabled() bool {
	if CMGrasshopperConfig.CMGrasshopper.API.Auth.Enabled == nil {
		return true
	}
	return *CMGrasshopperConfig.CMGrasshopper.API.Auth.Enabled
}

func checkCMGrasshopperConfigFile() error {
	if CMGrasshopperConfig.CMGrasshopper.Listen.Port == "" {
		return errors.New("config error: cm-grasshopper.listen.port is empty")
	}
	port, err := strconv.Atoi(CMGrasshopperConfig.CMGrasshopper.Listen.Port)
	if err != nil || port < 1 || port > 65535 {
		return errors.New("config error: cm-grasshopper.listen.port has invalid value")
	}

	if IsAPIAuthEnabled() {
		if CMGrasshopperConfig.CMGrasshopper.API.Username == "" {
			return errors.New("config error: cm-grasshopper.api.username is empty " +
				"(set it in the config file or via the GRASSHOPPER_API_USERNAME environment variable)")
		}
		if CMGrasshopperConfig.CMGrasshopper.API.Password == "" {
			return errors.New("config error: cm-grasshopper.api.password is empty " +
				"(set it in the config file or via the GRASSHOPPER_API_PASSWORD environment variable)")
		}
	}

	if err := checkSoftwareMigrationConfig(); err != nil {
		return err
	}

	if CMGrasshopperConfig.CMGrasshopper.Tumblebug.ServerPort == "" {
		return errors.New("config error: cm-grasshopper.tumblebug.ServerPort is empty")
	}
	port, err = strconv.Atoi(CMGrasshopperConfig.CMGrasshopper.Tumblebug.ServerPort)
	if err != nil || port < 1 || port > 65535 {
		return errors.New("config error: cm-grasshopper.tumblebug.ServerPort has invalid value")
	}
	// Refuse to start on empty credentials rather than coming up healthy and then
	// failing every software migration (the CB-Tumblebug call would be unauthorized).
	if CMGrasshopperConfig.CMGrasshopper.Tumblebug.Username == "" {
		return errors.New("config error: cm-grasshopper.tumblebug.username is empty " +
			"(set it in the config file or via the TB_API_USERNAME environment variable)")
	}
	if CMGrasshopperConfig.CMGrasshopper.Tumblebug.Password == "" {
		return errors.New("config error: cm-grasshopper.tumblebug.password is empty " +
			"(set it in the config file or via the TB_API_PASSWORD environment variable)")
	}

	if CMGrasshopperConfig.CMGrasshopper.K8s.JobWorkerCount < 1 {
		return errors.New("config error: cm-grasshopper.k8s.job_worker_count must be greater than 0")
	}
	if CMGrasshopperConfig.CMGrasshopper.K8s.JobLogFolder == "" {
		return errors.New("config error: cm-grasshopper.k8s.job_log_folder is empty")
	}
	if !fileutil.IsExist(CMGrasshopperConfig.CMGrasshopper.K8s.JobLogFolder) {
		return errors.New("config error: cm-grasshopper.k8s.job_log_folder (" +
			CMGrasshopperConfig.CMGrasshopper.K8s.JobLogFolder + ") is not exist")
	}

	return nil
}

func checkSoftwareMigrationConfig() error {
	if CMGrasshopperConfig.CMGrasshopper.Software.TempFolder == "" {
		return errors.New("config error: cm-grasshopper.software.temp_folder is empty")
	}
	if !fileutil.IsExist(CMGrasshopperConfig.CMGrasshopper.Software.TempFolder) {
		return errors.New("config error: cm-grasshopper.software.temp_folder (" +
			CMGrasshopperConfig.CMGrasshopper.Software.TempFolder + ") is not exist")
	}

	if CMGrasshopperConfig.CMGrasshopper.Software.LogFolder == "" {
		return errors.New("config error: cm-grasshopper.software.log_folder is empty")
	}
	if !fileutil.IsExist(CMGrasshopperConfig.CMGrasshopper.Software.LogFolder) {
		return errors.New("config error: cm-grasshopper.software.log_folder(" +
			CMGrasshopperConfig.CMGrasshopper.Software.LogFolder + ") is not exist")
	}

	if CMGrasshopperConfig.CMGrasshopper.Ansible.PlaybookRootPath == "" {
		return errors.New("config error: cm-grasshopper.ansible.playbook_root_path is empty")
	}
	if !fileutil.IsExist(CMGrasshopperConfig.CMGrasshopper.Ansible.PlaybookRootPath) {
		return errors.New("config error: cm-grasshopper.ansible.playbook_root_path (" +
			CMGrasshopperConfig.CMGrasshopper.Ansible.PlaybookRootPath + ") is not exist")
	}

	if CMGrasshopperConfig.CMGrasshopper.Honeybee.ServerPort == "" {
		return errors.New("config error: cm-grasshopper.honeybee.ServerPort is empty")
	}
	port, err := strconv.Atoi(CMGrasshopperConfig.CMGrasshopper.Honeybee.ServerPort)
	if err != nil || port < 1 || port > 65535 {
		return errors.New("config error: cm-grasshopper.honeybee.ServerPort has invalid value")
	}

	return nil
}

func readCMGrasshopperConfigFile() error {
	common.RootPath = os.Getenv(common.ModuleROOT)
	if len(common.RootPath) == 0 {
		homeDir, err := os.UserHomeDir()
		if err != nil {
			return err
		}

		common.RootPath = homeDir + "/." + strings.ToLower(common.ModuleName)
	}

	err := fileutil.CreateDirIfNotExist(common.RootPath)
	if err != nil {
		return err
	}

	ex, err := os.Executable()
	if err != nil {
		return err
	}

	// The conf directory next to the binary wins over the one under RootPath. It is
	// gitignored, so a stale copy there silently overrides the home-directory config.
	exPath := filepath.Dir(ex)
	configDir := exPath + "/conf"
	if !fileutil.IsExist(configDir) {
		configDir = common.RootPath + "/conf"
	}

	configPath := configDir + "/" + cmGrasshopperConfigFile
	data, err := os.ReadFile(configPath)
	if err != nil {
		return errors.New("can't find the config file (" + cmGrasshopperConfigFile + ")" + fmt.Sprintln() +
			"Must be placed in '." + strings.ToLower(common.ModuleName) + "/conf' directory " +
			"under user's home directory or 'conf' directory where running the binary " +
			"or 'conf' directory where placed in the path of '" + common.ModuleROOT + "' environment variable")
	}

	err = yaml.Unmarshal(data, &CMGrasshopperConfig)
	if err != nil {
		return err
	}
	applyEnvOverrides()
	log.Println("Loaded config: " + configPath)

	err = checkCMGrasshopperConfigFile()
	if err != nil {
		return err
	}

	return nil
}

// applyEnvOverrides lets credentials come from the environment, the way the rest
// of the stack is wired (cm-mayfly passes TB_API_USERNAME / TB_API_PASSWORD into
// the container), so an operator can run against non-default CB-Tumblebug
// credentials without editing the config file. A set variable wins over the file
// value; an unset one leaves the file value in place.
func applyEnvOverrides() {
	if v := os.Getenv("GRASSHOPPER_API_AUTH_ENABLED"); v != "" {
		if enabled, err := strconv.ParseBool(v); err == nil {
			CMGrasshopperConfig.CMGrasshopper.API.Auth.Enabled = &enabled
		}
	}
	if v := os.Getenv("GRASSHOPPER_API_USERNAME"); v != "" {
		CMGrasshopperConfig.CMGrasshopper.API.Username = v
	}
	if v := os.Getenv("GRASSHOPPER_API_PASSWORD"); v != "" {
		CMGrasshopperConfig.CMGrasshopper.API.Password = v
	}
	if v := os.Getenv("HONEYBEE_API_USERNAME"); v != "" {
		CMGrasshopperConfig.CMGrasshopper.Honeybee.Username = v
	}
	if v := os.Getenv("HONEYBEE_API_PASSWORD"); v != "" {
		CMGrasshopperConfig.CMGrasshopper.Honeybee.Password = v
	}
	if v := os.Getenv("TB_API_USERNAME"); v != "" {
		CMGrasshopperConfig.CMGrasshopper.Tumblebug.Username = v
	}
	if v := os.Getenv("TB_API_PASSWORD"); v != "" {
		CMGrasshopperConfig.CMGrasshopper.Tumblebug.Password = v
	}
}

func prepareCMGrasshopperConfig() error {
	err := readCMGrasshopperConfigFile()
	if err != nil {
		return err
	}

	return nil
}

func GetK8sInstallTimeout() time.Duration {
	minutes := CMGrasshopperConfig.CMGrasshopper.K8s.InstallTimeoutMin
	if minutes < 1 {
		minutes = 30
	}
	return time.Duration(minutes) * time.Minute
}

func GetK8sBackupTimeout() time.Duration {
	minutes := CMGrasshopperConfig.CMGrasshopper.K8s.BackupTimeoutMin
	if minutes < 1 {
		minutes = 30
	}
	return time.Duration(minutes) * time.Minute
}

func GetK8sRestoreTimeout() time.Duration {
	minutes := CMGrasshopperConfig.CMGrasshopper.K8s.RestoreTimeoutMin
	if minutes < 1 {
		minutes = 30
	}
	return time.Duration(minutes) * time.Minute
}
