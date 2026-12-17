package software

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/cloud-barista/cm-grasshopper/lib/config"
	"github.com/cloud-barista/cm-grasshopper/lib/ssh"
	"github.com/jollaman999/utils/logger"
)

// MigrateRepositoryConfiguration migrates repository configuration from source to target
func MigrateRepositoryConfiguration(sourceClient *ssh.Client, targetClient *ssh.Client, uuid string, migrationLogger *Logger) error {
	migrationLogger.Printf(INFO, "Starting repository configuration migration\n")

	// Step 1: Collect from source with specified directory
	sourceTmpDir := fmt.Sprintf("/tmp/system_migration_%d", time.Now().Unix())
	migrationLogger.Printf(INFO, "Collecting repository configuration from source system\n")
	output, err := executeScript(sourceClient, migrationLogger, "system_migrate.sh", "collect", sourceTmpDir)
	if err != nil {
		migrationLogger.Printf(ERROR, "Failed to collect repository configuration: %v\n", err)
		migrationLogger.Printf(DEBUG, "Collection output: %s\n", string(output))
		return fmt.Errorf("repository configuration collection failed: %v", err)
	}
	logger.Printf(DEBUG, false, "\n"+string(output))
	migrationLogger.Printf(DEBUG, "\n"+string(output))

	migrationLogger.Printf(INFO, "Repository configuration collection completed\n")

	// Step 2: Copy to cm-grasshopper intermediate storage
	// Targets of one execution run this concurrently under the same uuid, so each
	// run keeps its own backup directory; a shared one let a target receive
	// another source's repository configuration.
	localBackupDir, err := os.MkdirTemp(config.CMGrasshopperConfig.CMGrasshopper.Software.TempFolder, uuid+"-repo_backup-")
	if err != nil {
		return fmt.Errorf("failed to create local directory: %v", err)
	}
	defer deleteDir(localBackupDir)
	if err := copyFromRemoteToLocal(sourceClient, sourceTmpDir, localBackupDir, migrationLogger); err != nil {
		return fmt.Errorf("failed to copy repository config to local storage: %v", err)
	}

	// Step 3: Copy from cm-grasshopper to target
	targetTmpDir := fmt.Sprintf("/tmp/system_migration_deploy_%d", time.Now().Unix())
	if err := copyFromLocalToRemote(targetClient, localBackupDir, targetTmpDir, migrationLogger); err != nil {
		return fmt.Errorf("failed to copy repository config to target: %v", err)
	}

	// Step 4: Deploy on target
	migrationLogger.Printf(INFO, "Deploying repository configuration to target system\n")
	output, err = executeScript(targetClient, migrationLogger, "system_migrate.sh", "deploy", targetTmpDir)
	if err != nil {
		migrationLogger.Printf(ERROR, "Failed to deploy repository configuration: %v\n", err)
		migrationLogger.Printf(DEBUG, "Deployment output: %s\n", string(output))
		return fmt.Errorf("repository configuration deployment failed: %v", err)
	}
	logger.Printf(DEBUG, false, "\n"+string(output))
	migrationLogger.Printf(DEBUG, "\n"+string(output))

	migrationLogger.Printf(INFO, "Repository configuration deployment completed\n")

	// Step 5: Cleanup
	cleanupRemoteDir(sourceClient, sourceTmpDir, migrationLogger)
	cleanupRemoteDir(targetClient, targetTmpDir, migrationLogger)

	migrationLogger.Printf(INFO, "Repository configuration migration completed successfully\n")
	return nil
}

var (
	aptGPGErrorRe  = regexp.MustCompile(`GPG error: (.+?) (?:InRelease|Release):`)
	aptNotSignedRe = regexp.MustCompile(`The repository '(.+?) (?:InRelease|Release)' is not signed`)
)

// unverifiedAptRepos extracts the repositories whose signature apt could not
// verify from the output of apt update. Each entry is "<URL> <suite>", in order
// of first appearance and without duplicates.
func unverifiedAptRepos(output string) []string {
	var repos []string
	seen := map[string]bool{}
	for _, line := range strings.Split(output, "\n") {
		for _, re := range []*regexp.Regexp{aptGPGErrorRe, aptNotSignedRe} {
			m := re.FindStringSubmatch(line)
			if m == nil {
				continue
			}
			repo := strings.TrimSpace(m[1])
			if repo != "" && !seen[repo] {
				seen[repo] = true
				repos = append(repos, repo)
			}
			break
		}
	}
	return repos
}

// aptUpdateErrors returns the "E:" lines of apt update output that are not
// signature failures (see unverifiedAptRepos): trimmed, in order, without
// duplicates.
func aptUpdateErrors(output string) []string {
	var errs []string
	seen := map[string]bool{}
	for _, line := range strings.Split(output, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "E:") || aptNotSignedRe.MatchString(line) {
			continue
		}
		if !seen[line] {
			seen[line] = true
			errs = append(errs, line)
		}
	}
	return errs
}

// aptUpdateRetryDelays are the waits between attempts of the package index
// update (3 attempts in total).
var aptUpdateRetryDelays = []time.Duration{10 * time.Second, 20 * time.Second}

// runUpdateCommand runs cmd once on the target in its own SSH session.
func runUpdateCommand(client *ssh.Client, cmd string) ([]byte, error) {
	session, err := client.NewSessionWithRetry()
	if err != nil {
		return nil, fmt.Errorf("failed to create SSH session: %v", err)
	}
	defer func() {
		_ = session.Close()
	}()
	return session.CombinedOutput(sudoWrapper(cmd, client.SSHTarget.Password))
}

// updatePackageRepositories refreshes the package index on the target. It
// returns the repositories whose signature could not be verified; when those are
// the only reason apt update failed, err is nil. Other failures are retried and,
// if they persist, reported in err (together with any skipped repositories).
func updatePackageRepositories(client *ssh.Client, migrationLogger *Logger) ([]string, error) {
	migrationLogger.Printf(INFO, "Updating package repositories\n")

	// Use existing getSystemType function
	systemType, err := getSystemType(client, migrationLogger)
	if err != nil {
		return nil, fmt.Errorf("failed to detect system type: %v", err)
	}

	var updateCmd string
	switch systemType {
	case Debian:
		updateCmd = "LC_ALL=C apt-get -o DPkg::Lock::Timeout=120 update"
		migrationLogger.Printf(INFO, "Using APT package manager for Debian-based system\n")
	case RHEL:
		// Check if dnf is available first, fallback to yum
		if err := checkCommandExists(client, "dnf"); err == nil {
			updateCmd = "dnf clean all && dnf makecache"
			migrationLogger.Printf(INFO, "Using DNF package manager for RHEL-based system\n")
		} else {
			updateCmd = "yum clean all && yum makecache"
			migrationLogger.Printf(INFO, "Using YUM package manager for RHEL-based system\n")
		}
	default:
		return nil, fmt.Errorf("unsupported system type: %v", systemType)
	}

	migrationLogger.Printf(INFO, "Executing repository update command: %s\n", updateCmd)

	var (
		repos     []string
		otherErrs []string
		cmdErr    error
	)
	attempts := len(aptUpdateRetryDelays) + 1
	for attempt := 1; attempt <= attempts; attempt++ {
		var output []byte
		output, cmdErr = runUpdateCommand(client, updateCmd)
		// The full output is logged once per attempt, at DEBUG only.
		migrationLogger.Printf(DEBUG, "Repository update output: %s\n", string(output))
		if cmdErr == nil {
			repos, otherErrs = nil, nil
			break
		}

		repos, otherErrs = nil, nil
		if systemType == Debian {
			repos = unverifiedAptRepos(string(output))
			otherErrs = aptUpdateErrors(string(output))
			if len(repos) > 0 && len(otherErrs) == 0 {
				break // signature-only failure will not heal by retrying
			}
		}
		if attempt < attempts {
			migrationLogger.Printf(WARN, "Repository update failed (attempt %d of %d), retrying\n", attempt, attempts)
			time.Sleep(aptUpdateRetryDelays[attempt-1])
		}
	}

	for _, repo := range repos {
		migrationLogger.Printf(WARN, "Repository skipped: %s: signature could not be verified\n", repo)
	}
	if cmdErr != nil && (len(repos) == 0 || len(otherErrs) > 0) {
		if len(otherErrs) > 0 {
			return repos, fmt.Errorf("apt-get update failed: %s", strings.Join(otherErrs, "; "))
		}
		return repos, fmt.Errorf("repository update failed: %v", cmdErr)
	}
	if cmdErr == nil {
		migrationLogger.Printf(INFO, "Package repositories updated successfully\n")
	}
	return repos, nil
}

func checkCommandExists(client *ssh.Client, command string) error {
	session, err := client.NewSessionWithRetry()
	if err != nil {
		return err
	}
	defer func() {
		_ = session.Close()
	}()

	cmd := fmt.Sprintf("command -v %s", command)
	_, err = session.CombinedOutput(cmd)
	return err
}

// Helper functions for file transfer operations

func copyFromRemoteToLocal(client *ssh.Client, remotePath, localPath string, migrationLogger *Logger) error {
	migrationLogger.Printf(INFO, "Copying from remote %s to local %s\n", remotePath, localPath)

	// Create local directory
	if err := os.MkdirAll(localPath, 0755); err != nil {
		return fmt.Errorf("failed to create local directory: %v", err)
	}

	// Create tar archive on remote
	session, err := client.NewSessionWithRetry()
	if err != nil {
		return fmt.Errorf("failed to create SSH session: %v", err)
	}
	defer func() {
		_ = session.Close()
	}()

	// Create tar archive and stream it
	tarCmd := fmt.Sprintf("cd %s && tar -czf - .", remotePath)
	wrappedCmd := sudoWrapper(tarCmd, client.SSHTarget.Password)

	output, err := session.CombinedOutput(wrappedCmd)
	if err != nil {
		migrationLogger.Printf(ERROR, "Failed to create tar archive: %s\n", string(output))
		return fmt.Errorf("tar archive creation failed: %s", string(output))
	}

	// Save tar content to local file
	tarFile := filepath.Join(localPath, "backup.tar.gz")
	if err := os.WriteFile(tarFile, output, 0644); err != nil {
		return fmt.Errorf("failed to write tar file: %v", err)
	}

	migrationLogger.Printf(INFO, "Successfully copied remote data to local storage\n")
	return nil
}

func copyFromLocalToRemote(client *ssh.Client, localPath, remotePath string, migrationLogger *Logger) error {
	migrationLogger.Printf(INFO, "Copying from local %s to remote %s\n", localPath, remotePath)

	tarFile := filepath.Join(localPath, "backup.tar.gz")

	// Read local tar file
	tarData, err := os.ReadFile(tarFile)
	if err != nil {
		return fmt.Errorf("failed to read local tar file: %v", err)
	}

	// Create remote directory
	session, err := client.NewSessionWithRetry()
	if err != nil {
		return fmt.Errorf("failed to create SSH session: %v", err)
	}
	defer func() {
		_ = session.Close()
	}()

	mkdirCmd := fmt.Sprintf("mkdir -p %s", remotePath)
	output, err := session.CombinedOutput(mkdirCmd)
	if err != nil {
		return fmt.Errorf("failed to create remote directory: %s", string(output))
	}

	// Transfer and extract tar file
	session2, err := client.NewSessionWithRetry()
	if err != nil {
		return fmt.Errorf("failed to create SSH session: %v", err)
	}
	defer func() {
		_ = session2.Close()
	}()

	// Create a script that reads stdin and extracts it
	extractScript := fmt.Sprintf(`
		cat > %s/backup.tar.gz
		cd %s && tar -xzf backup.tar.gz
		rm %s/backup.tar.gz
	`, remotePath, remotePath, remotePath)

	stdin, err := session2.StdinPipe()
	if err != nil {
		return fmt.Errorf("failed to create stdin pipe: %v", err)
	}

	if err := session2.Start(extractScript); err != nil {
		return fmt.Errorf("failed to start extract command: %v", err)
	}

	// Write tar data to stdin
	if _, err := stdin.Write(tarData); err != nil {
		return fmt.Errorf("failed to write tar data: %v", err)
	}
	_ = stdin.Close()

	if err := session2.Wait(); err != nil {
		return fmt.Errorf("extract command failed: %v", err)
	}

	migrationLogger.Printf(INFO, "Successfully copied local data to remote storage\n")
	return nil
}

func cleanupRemoteDir(client *ssh.Client, remotePath string, migrationLogger *Logger) {
	if remotePath == "" {
		return
	}

	migrationLogger.Printf(DEBUG, "Cleaning up remote directory: %s\n", remotePath)

	session, err := client.NewSessionWithRetry()
	if err != nil {
		migrationLogger.Printf(WARN, "Failed to create SSH session for cleanup: %v\n", err)
		return
	}
	defer func() {
		_ = session.Close()
	}()

	cleanupCmd := fmt.Sprintf("rm -rf %s", remotePath)
	wrappedCmd := sudoWrapper(cleanupCmd, client.SSHTarget.Password)
	output, err := session.CombinedOutput(wrappedCmd)
	if err != nil {
		migrationLogger.Printf(WARN, "Failed to cleanup remote directory %s: %s\n", remotePath, string(output))
	} else {
		migrationLogger.Printf(DEBUG, "Successfully cleaned up remote directory: %s\n", remotePath)
	}
}
