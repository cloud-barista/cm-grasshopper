package software

import (
	"fmt"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/cloud-barista/cm-grasshopper/lib/ssh"
	softwaremodel "github.com/cloud-barista/cm-grasshopper/smdl"
)

// binaryUserInfo holds the resolved owner of a migrated binary on the source host.
type binaryUserInfo struct {
	uid   int32
	gid   int32
	uname string
	gname string
	home  string
	shell string
}

// envDenyList contains environment variables that are managed by the shell,
// the login session or systemd at runtime, so they must not be propagated to
// the target's /etc/environment (or to a command-based start line).
var envDenyList = map[string]bool{
	"USER":                     true,
	"LOGNAME":                  true,
	"HOME":                     true,
	"PWD":                      true,
	"OLDPWD":                   true,
	"SHELL":                    true,
	"SHLVL":                    true,
	"TERM":                     true,
	"MAIL":                     true,
	"_":                        true,
	"PATH":                     true,
	"HOSTNAME":                 true,
	"LS_COLORS":                true,
	"container":                true,
	"SYSTEMD_EXEC_PID":         true,
	"INVOCATION_ID":            true,
	"JOURNAL_STREAM":           true,
	"NOTIFY_SOCKET":            true,
	"LISTEN_PID":               true,
	"LISTEN_FDS":               true,
	"LISTEN_FDNAMES":           true,
	"MANAGERPID":               true,
	"SSH_CLIENT":               true,
	"SSH_CONNECTION":           true,
	"SSH_TTY":                  true,
	"XDG_RUNTIME_DIR":          true,
	"XDG_SESSION_ID":           true,
	"XDG_SESSION_TYPE":         true,
	"XDG_SESSION_CLASS":        true,
	"DBUS_SESSION_BUS_ADDRESS": true,
}

// runSSHCommand runs a command on the given host wrapped with sudo and returns
// its combined output as a string.
func runSSHCommand(client *ssh.Client, cmd string) (string, error) {
	wrapped := sudoWrapper(cmd, client.SSHTarget.Password)

	var output []byte
	var err error

	// Retry the whole command (fresh session each attempt) so a connection reset
	// mid-transfer self-heals instead of aborting the migration. NewSessionWithRetry
	// rebuilds the transport when it detects the connection is dead.
	for attempt := 0; attempt < 3; attempt++ {
		session, sessErr := client.NewSessionWithRetry()
		if sessErr != nil {
			return "", fmt.Errorf("failed to create session: %v", sessErr)
		}

		output, err = session.CombinedOutput(wrapped)
		_ = session.Close()

		if err == nil || !ssh.IsConnBroken(err) {
			break
		}
	}

	return string(output), err
}

// wineInstaller installs the Wine runtime on the target host. It is idempotent
// (the script no-ops when Wine is already present).
func wineInstaller(client *ssh.Client, migrationLogger *Logger) error {
	migrationLogger.Printf(INFO, "Installing Wine runtime...\n")
	output, err := executeScript(client, migrationLogger, "install_wine.sh")
	if err != nil && len(output) == 0 {
		migrationLogger.Printf(ERROR, "Failed to execute Wine installation script: %v\n", err)
		return fmt.Errorf("wine installation failed: %v", err)
	}
	migrationLogger.Println(DEBUG, string(output))
	return nil
}

// remotePathType reports whether the given path is a "dir", "file" or "none"
// (does not exist) on the remote host.
func remotePathType(client *ssh.Client, path string) string {
	out, _ := runSSHCommand(client, fmt.Sprintf("if [ -d '%s' ]; then echo dir; elif [ -e '%s' ]; then echo file; else echo none; fi", path, path))
	return strings.TrimSpace(out)
}

// systemPrefixDenyList holds paths that must never be treated as a self-contained
// application prefix. Copying one of these wholesale would drag in the entire base
// system, so a binary living directly under them falls back to a single-file copy.
var systemPrefixDenyList = map[string]bool{
	"/": true, "/usr": true, "/usr/local": true, "/opt": true,
	"/bin": true, "/sbin": true, "/usr/bin": true, "/usr/sbin": true,
	"/usr/local/bin": true, "/usr/local/sbin": true, "/lib": true, "/lib64": true,
	"/usr/lib": true, "/var": true, "/etc": true, "/home": true, "/root": true,
	"/tmp": true, "/srv": true, "/mnt": true,
}

// selfContainedMarkers are sibling directories a self-contained install keeps
// next to its bin/ (its own libraries, config and loadable modules).
var selfContainedMarkers = []string{"lib", "lib64", "libexec", "conf", "etc", "modules", "htdocs", "share", "include"}

// selfContainedPrefix returns the install prefix of a source-built application
// when its binary lives at "<prefix>/bin/<name>" (or sbin/) and the prefix looks
// self-contained, e.g. /usr/local/apache2/bin/httpd -> /usr/local/apache2. Such
// installs keep apachectl, the loadable modules, the SONAME symlinks and the
// config (with the operator's port changes) next to the ELF binary, so copying
// only the ELF leaves the service unable to start.
//
// Detection is structural rather than location-based: the prefix is accepted for
// ANY path (not just /opt or /usr/local) as long as it is not a shared system
// root and the source actually has at least one marker sibling (lib/, conf/, ...)
// next to bin/. This avoids wholesale-copying an arbitrary directory that merely
// contains a bin/ subdir, while supporting custom locations (/srv/app, /data/...).
// Returns "" for an ordinary system binary that should be copied on its own.
func selfContainedPrefix(sourceClient *ssh.Client, binaryPath string, migrationLogger *Logger) string {
	bp := strings.TrimRight(strings.TrimSpace(binaryPath), "/")
	dir := filepath.Dir(bp)
	if base := filepath.Base(dir); base != "bin" && base != "sbin" {
		return ""
	}
	prefix := filepath.Dir(dir)
	if prefix == "" || prefix == "/" || systemPrefixDenyList[prefix] {
		return ""
	}

	for _, marker := range selfContainedMarkers {
		if remotePathType(sourceClient, prefix+"/"+marker) == "dir" {
			migrationLogger.Printf(DEBUG, "Detected self-contained prefix %s (marker: %s)\n", prefix, marker)
			return prefix
		}
	}
	return ""
}

// isUnderCopiedPath returns true if path equals or is located under any path
// already copied to the target. Used to skip configs/data dirs that are already
// included in the binary or dependency directory copy.
func isUnderCopiedPath(copied map[string]bool, path string) bool {
	for cp := range copied {
		base := strings.TrimRight(cp, "/")
		if path == cp || path == base || strings.HasPrefix(path, base+"/") {
			return true
		}
	}
	return false
}

// remoteSymlinkTarget returns the raw link target of path and whether path is a
// symlink on the remote host. The target is exactly what `readlink` reports (it
// may be relative or absolute), so it can be recreated verbatim on the target.
func remoteSymlinkTarget(client *ssh.Client, path string) (string, bool) {
	out, _ := runSSHCommand(client, fmt.Sprintf("if [ -L '%s' ]; then readlink '%s'; else echo '__NOT_A_SYMLINK__'; fi", path, path))
	out = strings.TrimSpace(out)
	if out == "" || out == "__NOT_A_SYMLINK__" {
		return "", false
	}
	return out, true
}

// remoteRealPath returns the fully resolved (symlink-free) path on the remote host.
func remoteRealPath(client *ssh.Client, path string) string {
	out, _ := runSSHCommand(client, fmt.Sprintf("readlink -f '%s'", path))
	return strings.TrimSpace(out)
}

// copyPathWithChunks copies a file or directory from the source host to the same
// absolute path on the target host, preserving numeric ownership and permissions.
//
// If path is a symlink (e.g. catalina.home = /opt/tomcat/latest -> /opt/tomcat/
// apache-tomcat-10.x), it copies the resolved real target first (so the data
// exists on the target) and then recreates the symlink itself. A plain tar of a
// symlink would otherwise archive only the dangling link.
func copyPathWithChunks(sourceClient, targetClient *ssh.Client, path string, uuid string, migrationLogger *Logger) error {
	if linkTarget, isLink := remoteSymlinkTarget(sourceClient, path); isLink {
		realPath := remoteRealPath(sourceClient, path)
		migrationLogger.Printf(INFO, "%s is a symlink -> %s (real: %s)\n", path, linkTarget, realPath)

		if realPath != "" && realPath != path {
			if err := copyResolvedPath(sourceClient, targetClient, realPath, uuid, migrationLogger); err != nil {
				return err
			}
		}

		// Recreate the symlink on the target (mkdir parent first in case it differs).
		recreateCmd := fmt.Sprintf("mkdir -p \"$(dirname '%s')\" && ln -sfn '%s' '%s'", path, linkTarget, path)
		if out, err := runSSHCommand(targetClient, recreateCmd); err != nil {
			return fmt.Errorf("failed to recreate symlink %s -> %s: %s", path, linkTarget, out)
		}
		migrationLogger.Printf(INFO, "Recreated symlink %s -> %s on target\n", path, linkTarget)
		return nil
	}

	return copyResolvedPath(sourceClient, targetClient, path, uuid, migrationLogger)
}

// copyResolvedPath copies a real (non-symlink) file or directory from the source
// host to the same absolute path on the target host using a chunked, tar-based
// transfer. It is binary-safe and preserves numeric ownership and permissions, so
// it works for both directories (e.g. /opt/tomcat, /opt/jdk) and individual files.
func copyResolvedPath(sourceClient, targetClient *ssh.Client, path string, uuid string, migrationLogger *Logger) error {
	parent := filepath.Dir(path)
	base := filepath.Base(path)

	tempDir := fmt.Sprintf("/tmp/grasshopper_bin_%s", uuid)
	chunkPrefix := fmt.Sprintf("%s/chunk_", tempDir)
	chunkSize := "5M"

	migrationLogger.Printf(INFO, "Starting chunked copy of %s\n", path)

	createChunksCmd := fmt.Sprintf(`
        rm -rf '%s' &&
        mkdir -p '%s' &&
        cd '%s' &&
        tar --numeric-owner -czf - '%s' | split -d -b %s - '%s'
    `, tempDir, tempDir, parent, base, chunkSize, chunkPrefix)

	if out, err := runSSHCommand(sourceClient, createChunksCmd); err != nil {
		return fmt.Errorf("failed to create chunks for %s: %s", path, out)
	}

	listChunksCmd := fmt.Sprintf("ls -1 '%s'* 2>/dev/null | wc -l", chunkPrefix)
	out, err := runSSHCommand(sourceClient, listChunksCmd)
	if err != nil {
		return fmt.Errorf("failed to list chunks: %v", err)
	}

	chunkCount, _ := strconv.Atoi(strings.TrimSpace(out))
	migrationLogger.Printf(INFO, "Created %d chunks for transfer of %s\n", chunkCount, path)

	if chunkCount == 0 {
		return fmt.Errorf("no chunks were created for %s", path)
	}

	targetTempDir := tempDir
	if _, err := runSSHCommand(targetClient, fmt.Sprintf("rm -rf '%s' && mkdir -p '%s'", targetTempDir, targetTempDir)); err != nil {
		return fmt.Errorf("failed to create target temp dir: %v", err)
	}

	for i := 0; i < chunkCount; i++ {
		chunkName := fmt.Sprintf("chunk_%02d", i)
		migrationLogger.Printf(DEBUG, "Transferring chunk %d/%d: %s\n", i+1, chunkCount, chunkName)

		if err := transferChunk(sourceClient, targetClient, tempDir, targetTempDir, chunkName, migrationLogger); err != nil {
			return fmt.Errorf("failed to transfer chunk %s: %v", chunkName, err)
		}
	}

	reassembleCmd := fmt.Sprintf(`
        mkdir -p '%s' &&
        cd '%s' &&
        for i in $(seq -f "%%02g" 0 %d); do
            cat '%s'/chunk_$i
        done | tar --numeric-owner -xzf - &&
        rm -rf '%s'
    `, parent, parent, chunkCount-1, targetTempDir, targetTempDir)

	if out, err := runSSHCommand(targetClient, reassembleCmd); err != nil {
		return fmt.Errorf("failed to reassemble chunks for %s: %s", path, out)
	}

	_, _ = runSSHCommand(sourceClient, fmt.Sprintf("rm -rf '%s'", tempDir))

	migrationLogger.Printf(INFO, "Successfully copied %s\n", path)
	return nil
}

// resolveSourceUser resolves the owner (user/group) of the binary on the source
// host from its collected UID/GID. Returns nil if no UID information is available.
func resolveSourceUser(client *ssh.Client, binary *softwaremodel.BinaryMigrationInfo, migrationLogger *Logger) *binaryUserInfo {
	if len(binary.UIDs) == 0 {
		migrationLogger.Printf(WARN, "No UID information for binary %s, skipping user creation\n", binary.Name)
		return nil
	}

	info := &binaryUserInfo{uid: binary.UIDs[0]}
	if len(binary.GIDs) > 0 {
		info.gid = binary.GIDs[0]
	}

	// name:x:uid:gid:gecos:home:shell
	if out, err := runSSHCommand(client, fmt.Sprintf("getent passwd %d", info.uid)); err == nil {
		line := strings.TrimSpace(out)
		parts := strings.Split(line, ":")
		if len(parts) >= 7 {
			info.uname = parts[0]
			info.home = parts[5]
			info.shell = parts[6]
			if g, gerr := strconv.Atoi(parts[3]); gerr == nil {
				info.gid = int32(g)
			}
		}
	}

	// name:x:gid:members
	if out, err := runSSHCommand(client, fmt.Sprintf("getent group %d", info.gid)); err == nil {
		gline := strings.TrimSpace(out)
		gparts := strings.Split(gline, ":")
		if len(gparts) >= 1 && gparts[0] != "" {
			info.gname = gparts[0]
		}
	}

	// Fallbacks when /etc/passwd lookup did not return an entry.
	if info.uname == "" {
		info.uname = binary.Name
	}
	if info.gname == "" {
		info.gname = info.uname
	}
	if info.home == "" {
		info.home = binary.BinaryPath
	}
	if info.home == "" {
		info.home = "/home/" + info.uname
	}
	if info.shell == "" {
		info.shell = "/bin/false"
	}

	return info
}

// createBinaryUserOnTarget recreates the binary's owner (group then user) on the
// target host. It matches accounts by NAME, not by UID/GID number: the unit runs
// as User=<name>, so the named account must exist even when the source's numeric
// UID/GID collides with an unrelated account on the target base image (e.g. the
// source's tomcat UID 998 maps to `lxd` on the Ubuntu cloud image — checking by
// number alone wrongly "skipped" creation and left the unit unresolvable, failing
// with systemd 217/USER). The source UID/GID is preferred but falls back to a
// system-assigned one on collision, after which the copied paths (whose tarball
// preserved the source numeric owner) are re-owned by name so they belong to the
// runtime user regardless of the final numbers.
func createBinaryUserOnTarget(client *ssh.Client, info *binaryUserInfo, ownedPaths []string, migrationLogger *Logger) error {
	if info == nil || info.uname == "" {
		return nil
	}

	// Group: reuse an existing group with the same name, else create it preferring
	// the source GID and falling back to a system-assigned GID when it is taken.
	if gout, _ := runSSHCommand(client, fmt.Sprintf("getent group %s", info.gname)); strings.TrimSpace(gout) != "" {
		migrationLogger.Printf(INFO, "Group %s already exists on target, reusing\n", info.gname)
	} else if out, err := runSSHCommand(client, fmt.Sprintf("groupadd -g %d %s", info.gid, info.gname)); err != nil {
		migrationLogger.Printf(WARN, "groupadd -g %d %s failed (%s); retrying with a system-assigned GID\n",
			info.gid, info.gname, strings.TrimSpace(out))
		if out2, err2 := runSSHCommand(client, fmt.Sprintf("groupadd %s", info.gname)); err2 != nil {
			migrationLogger.Printf(WARN, "Failed to create group %s: %s\n", info.gname, strings.TrimSpace(out2))
		} else {
			migrationLogger.Printf(INFO, "Created group %s (system-assigned GID)\n", info.gname)
		}
	} else {
		migrationLogger.Printf(INFO, "Created group %s (gid=%d)\n", info.gname, info.gid)
	}

	// Resolve the group's effective GID (whatever it ended up being) for useradd -g.
	effectiveGID := info.gid
	if gline, _ := runSSHCommand(client, fmt.Sprintf("getent group %s", info.gname)); strings.TrimSpace(gline) != "" {
		parts := strings.Split(strings.TrimSpace(gline), ":")
		if len(parts) >= 3 {
			if g, gerr := strconv.Atoi(parts[2]); gerr == nil {
				effectiveGID = int32(g)
			}
		}
	}

	// User: reuse an existing user with the same name, else create it preferring the
	// source UID and falling back to a system-assigned UID when it is taken.
	if uout, _ := runSSHCommand(client, fmt.Sprintf("getent passwd %s", info.uname)); strings.TrimSpace(uout) != "" {
		migrationLogger.Printf(INFO, "User %s already exists on target, reusing\n", info.uname)
	} else {
		// -M: do not create/populate a home dir; the binary path was already copied.
		useraddCmd := fmt.Sprintf("useradd -M -u %d -g %d -d %s -s %s %s",
			info.uid, effectiveGID, info.home, info.shell, info.uname)
		if out, err := runSSHCommand(client, useraddCmd); err != nil {
			migrationLogger.Printf(WARN, "useradd with UID %d for %s failed (%s); retrying with a system-assigned UID\n",
				info.uid, info.uname, strings.TrimSpace(out))
			retryCmd := fmt.Sprintf("useradd -M -g %d -d %s -s %s %s",
				effectiveGID, info.home, info.shell, info.uname)
			if out2, err2 := runSSHCommand(client, retryCmd); err2 != nil {
				if recheck, _ := runSSHCommand(client, fmt.Sprintf("getent passwd %s", info.uname)); strings.TrimSpace(recheck) == "" {
					return fmt.Errorf("failed to create user %s: %s", info.uname, strings.TrimSpace(out2))
				}
			}
			migrationLogger.Printf(INFO, "Created user %s (system-assigned UID, gid=%d)\n", info.uname, effectiveGID)
		} else {
			migrationLogger.Printf(INFO, "Created user %s (uid=%d, gid=%d, home=%s, shell=%s)\n",
				info.uname, info.uid, effectiveGID, info.home, info.shell)
		}
	}

	// Re-own the application's own paths (install root + data dirs) to the runtime
	// user by NAME. The tarball preserved the source's numeric UID/GID, which may map
	// to an unrelated account on the target, so this guarantees the service user
	// actually owns its files. Shared dependency paths are intentionally excluded.
	for _, path := range ownedPaths {
		path = strings.TrimSpace(path)
		if path == "" {
			continue
		}

		// An install dir is often reached through a symlink (e.g.
		// /opt/tomcat -> /opt/apache-tomcat-11.0.24). "chown -R" on the symlink only
		// re-owns the link and leaves the real tree owned by the source's numeric
		// UID; the runtime user then cannot traverse a 0750 install dir and the
		// service dies at exec with 203/EXEC. Re-own the symlink itself, then re-own
		// the resolved real path recursively (readlink -f is a no-op on a real path).
		resolved := path
		if out, _ := runSSHCommand(client, fmt.Sprintf("readlink -f '%s'", path)); strings.TrimSpace(out) != "" {
			resolved = strings.TrimSpace(out)
		}
		if resolved != path {
			_, _ = runSSHCommand(client, fmt.Sprintf("chown -h %s:%s '%s'", info.uname, info.gname, path))
		}
		if out, err := runSSHCommand(client, fmt.Sprintf("chown -R %s:%s '%s'", info.uname, info.gname, resolved)); err != nil {
			migrationLogger.Printf(WARN, "Failed to chown %s to %s:%s: %s\n", resolved, info.uname, info.gname, strings.TrimSpace(out))
		}
	}

	return nil
}

// applyBinaryEnvironment writes the binary's application-relevant environment
// variables (e.g. JAVA_HOME) to the target's /etc/environment so they survive
// reboots. Shell/session/systemd-managed variables are filtered out.
func applyBinaryEnvironment(client *ssh.Client, binary *softwaremodel.BinaryMigrationInfo, migrationLogger *Logger) error {
	var script strings.Builder
	script.WriteString("touch /etc/environment\n")

	var applied []string
	for _, env := range binary.Envs {
		env = strings.TrimSpace(env)
		if env == "" {
			continue
		}

		idx := strings.Index(env, "=")
		if idx <= 0 {
			continue
		}
		key := env[:idx]
		value := env[idx+1:]

		if envDenyList[key] {
			continue
		}

		escapedValue := strings.ReplaceAll(value, `"`, `\"`)
		fmt.Fprintf(&script, "sed -i '/^%s=/d' /etc/environment\n", key)
		fmt.Fprintf(&script, "echo '%s=\"%s\"' >> /etc/environment\n", key, escapedValue)
		applied = append(applied, key)
	}

	if len(applied) == 0 {
		migrationLogger.Printf(INFO, "No application environment variables to apply for %s\n", binary.Name)
		return nil
	}

	if out, err := runSSHCommand(client, script.String()); err != nil {
		return fmt.Errorf("failed to apply environment variables: %s", out)
	}

	migrationLogger.Printf(INFO, "Applied environment variables to /etc/environment: %s\n", strings.Join(applied, ", "))
	return nil
}

// findBinaryServiceFile looks for a systemd unit file related to the binary on
// the source host. Returns the resolved unit file path, the unit name and whether
// the unit is enabled. An empty path means no systemd unit was found.
func findBinaryServiceFile(client *ssh.Client, name string, migrationLogger *Logger) (string, string, bool) {
	findCmd := fmt.Sprintf("find /etc/systemd/system /usr/lib/systemd/system /lib/systemd/system -maxdepth 2 -name '*%s*.service' 2>/dev/null", name)
	out, _ := runSSHCommand(client, findCmd)

	var candidate string
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		// Skip the *.wants/ symlinks; we want the real unit file.
		if strings.Contains(line, ".wants/") {
			continue
		}
		candidate = line
		// Prefer locally-defined units in /etc/systemd/system.
		if strings.HasPrefix(line, "/etc/systemd/system/") {
			break
		}
	}

	if candidate == "" {
		return "", "", false
	}

	realPath := candidate
	if out, _ := runSSHCommand(client, fmt.Sprintf("readlink -f '%s'", candidate)); strings.TrimSpace(out) != "" {
		realPath = strings.TrimSpace(out)
	}

	unitName := filepath.Base(realPath)

	enabled := false
	if out, _ := runSSHCommand(client, fmt.Sprintf("systemctl is-enabled %s 2>/dev/null", unitName)); strings.TrimSpace(out) == "enabled" {
		enabled = true
	}

	migrationLogger.Printf(INFO, "Found systemd unit for %s: %s (enabled=%v)\n", name, realPath, enabled)
	return realPath, unitName, enabled
}

// reloadEnableStart runs daemon-reload, optionally enables, then starts the unit
// on the target and verifies it became active.
func reloadEnableStart(targetClient *ssh.Client, unitName string, enabled bool, migrationLogger *Logger) error {
	if out, err := runSSHCommand(targetClient, "systemctl daemon-reload"); err != nil {
		migrationLogger.Printf(WARN, "systemctl daemon-reload failed: %s\n", out)
	}

	if enabled {
		if out, err := runSSHCommand(targetClient, fmt.Sprintf("systemctl enable %s", unitName)); err != nil {
			migrationLogger.Printf(WARN, "Failed to enable %s: %s\n", unitName, out)
		} else {
			migrationLogger.Printf(INFO, "Enabled service %s on target\n", unitName)
		}
	}

	if out, err := runSSHCommand(targetClient, fmt.Sprintf("systemctl start %s", unitName)); err != nil {
		return fmt.Errorf("failed to start service %s: %s", unitName, out)
	}

	if out, _ := runSSHCommand(targetClient, fmt.Sprintf("systemctl is-active %s", unitName)); strings.TrimSpace(out) != "active" {
		return fmt.Errorf("service %s is not active after start (state: %s)", unitName, strings.TrimSpace(out))
	}

	migrationLogger.Printf(INFO, "Service %s started and active on target\n", unitName)
	return nil
}

// copyAndStartUnit copies an existing systemd unit file from the source to the
// same path on the target and starts it.
func copyAndStartUnit(sourceClient, targetClient *ssh.Client, unitPath, unitName string, enabled bool, migrationLogger *Logger) error {
	migrationLogger.Printf(INFO, "Migrating systemd unit %s (%s)\n", unitName, unitPath)
	if err := copyFile(sourceClient, targetClient, unitPath, migrationLogger); err != nil {
		return fmt.Errorf("failed to copy systemd unit file %s: %v", unitPath, err)
	}
	return reloadEnableStart(targetClient, unitName, enabled, migrationLogger)
}

// synthesizeAndStartUnit generates a systemd unit for a binary that was NOT
// managed by systemd on the source (started directly from the command line). The
// captured command line becomes ExecStart of a Type=simple service, supervised by
// systemd on the target — a modern replacement for the legacy /etc/rc.local trick.
//
// Known limitation: assumes the captured process is the long-running foreground
// daemon (true for most servers, e.g. java). A forking wrapper would need
// Type=forking with a PIDFile, which we cannot infer generically.
// binaryBaseName returns a lower-cased identifier for the software, used to match
// app-specific rules.
func binaryBaseName(binary *softwaremodel.BinaryMigrationInfo) string {
	switch {
	case binary.Name != "":
		return strings.ToLower(filepath.Base(binary.Name))
	case binary.BinaryPath != "":
		return strings.ToLower(filepath.Base(binary.BinaryPath))
	case len(binary.CmdlineSlice) > 0:
		return strings.ToLower(filepath.Base(binary.CmdlineSlice[0]))
	default:
		return ""
	}
}

// foregroundExecStart returns an ExecStart that forces a known self-daemonizing
// binary to stay in the foreground, so it can be supervised as Type=simple.
// ok=false means no special handling is needed.
func foregroundExecStart(binary *softwaremodel.BinaryMigrationInfo) (string, bool) {
	switch binaryBaseName(binary) {
	case "nginx":
		// nginx daemonizes by default; "daemon off;" keeps it in the foreground.
		bin := binary.BinaryPath
		if bin == "" || !strings.HasPrefix(bin, "/") {
			bin = "nginx"
		}
		return fmt.Sprintf("%s -g 'daemon off;'", bin), true
	default:
		return "", false
	}
}

func synthesizeAndStartUnit(targetClient *ssh.Client, binary *softwaremodel.BinaryMigrationInfo, info *binaryUserInfo, migrationLogger *Logger) error {
	if len(binary.CmdlineSlice) == 0 {
		return fmt.Errorf("cannot synthesize a systemd unit for %s: no command line captured", binary.Name)
	}

	unitName := binary.Name + ".service"
	unitPath := "/etc/systemd/system/" + unitName

	var userName, groupName string
	if info != nil {
		userName = info.uname
		groupName = info.gname
	}

	// Only "forking" is trusted from the source; everything else falls back to
	// "simple". A wrong "forking" would make systemd wait forever for a foreground
	// process (e.g. java) to exit, so we are conservative here.
	serviceType := "simple"
	if binary.ServiceType == "forking" {
		serviceType = "forking"
	}

	execStart := strings.Join(binary.CmdlineSlice, " ")

	// Self-daemonizing binaries are coerced to run in the foreground so systemd can
	// supervise them directly as Type=simple. Their captured command line is also
	// unreliable (they rewrite their process title), so we rebuild ExecStart.
	if fixed, ok := foregroundExecStart(binary); ok {
		migrationLogger.Printf(INFO, "Applying foreground start fix for %s: %s\n", binary.Name, fixed)
		execStart = fixed
		serviceType = "simple"
	}

	var unit strings.Builder
	unit.WriteString("[Unit]\n")
	fmt.Fprintf(&unit, "Description=%s (migrated by cm-grasshopper)\n", binary.Name)
	unit.WriteString("After=network.target\n\n")
	unit.WriteString("[Service]\n")
	fmt.Fprintf(&unit, "Type=%s\n", serviceType)
	if serviceType == "forking" && binary.PIDFile != "" {
		fmt.Fprintf(&unit, "PIDFile=%s\n", binary.PIDFile)
	}
	if userName != "" {
		fmt.Fprintf(&unit, "User=%s\n", userName)
	}
	if groupName != "" {
		fmt.Fprintf(&unit, "Group=%s\n", groupName)
	}
	if binary.WorkingDirectory != "" {
		fmt.Fprintf(&unit, "WorkingDirectory=%s\n", binary.WorkingDirectory)
	}
	emitted := make(map[string]bool)
	for _, env := range binary.Envs {
		env = strings.TrimSpace(env)
		idx := strings.Index(env, "=")
		if idx <= 0 {
			continue
		}
		key := env[:idx]
		value := env[idx+1:]
		if envDenyList[key] {
			continue
		}
		escaped := strings.ReplaceAll(value, `"`, `\"`)
		fmt.Fprintf(&unit, "Environment=\"%s=%s\"\n", key, escaped)
		emitted[key] = true
	}
	// Wine apps must point at their bottle. Use the dedicated WinePrefix field so the
	// unit is correct even when WINEPREFIX was not captured in the process environment.
	if binary.IsWine && binary.WinePrefix != "" && !emitted["WINEPREFIX"] {
		fmt.Fprintf(&unit, "Environment=\"WINEPREFIX=%s\"\n", binary.WinePrefix)
	}
	fmt.Fprintf(&unit, "ExecStart=%s\n", execStart)
	unit.WriteString("Restart=on-failure\n\n")
	unit.WriteString("[Install]\n")
	unit.WriteString("WantedBy=multi-user.target\n")

	migrationLogger.Printf(INFO, "Synthesizing systemd unit at %s\n", unitPath)

	writeCmd := fmt.Sprintf("cat > '%s' << 'GRASSHOPPER_UNIT_EOF'\n%s\nGRASSHOPPER_UNIT_EOF\nchmod 644 '%s'",
		unitPath, unit.String(), unitPath)

	if out, err := runSSHCommand(targetClient, writeCmd); err != nil {
		return fmt.Errorf("failed to write synthesized unit: %s", out)
	}

	// A synthesized unit is always enabled so the service survives reboots.
	return reloadEnableStart(targetClient, unitName, true, migrationLogger)
}

// pidFileEnvKey reports whether an environment variable names a PID file, such
// as Tomcat's CATALINA_PID.
func pidFileEnvKey(key string) bool {
	k := strings.ToUpper(strings.TrimSpace(key))
	return strings.HasSuffix(k, "_PID") || strings.HasSuffix(k, "PIDFILE") || strings.HasSuffix(k, "PID_FILE")
}

// stalePIDFiles returns the PID files of the binary (the unit's PIDFile= and
// PID file environment variables) that lie inside a path copied from the source.
// Such a file holds a PID of the source host. On the target that PID may belong
// to an unrelated process, and start scripts like Tomcat's catalina.sh then
// refuse to start because they believe the service is already running.
func stalePIDFiles(binary *softwaremodel.BinaryMigrationInfo, copied map[string]bool) []string {
	candidates := []string{binary.PIDFile}
	for _, env := range binary.Envs {
		env = strings.TrimSpace(env)
		idx := strings.Index(env, "=")
		if idx <= 0 || !pidFileEnvKey(env[:idx]) {
			continue
		}
		candidates = append(candidates, env[idx+1:])
	}

	seen := make(map[string]bool)
	var files []string
	for _, p := range candidates {
		p = strings.TrimSpace(p)
		if !strings.HasPrefix(p, "/") || strings.Contains(p, "'") {
			continue
		}
		p = filepath.Clean(p)
		if seen[p] {
			continue
		}
		for cp := range copied {
			if strings.HasPrefix(p, strings.TrimRight(cp, "/")+"/") {
				seen[p] = true
				files = append(files, p)
				break
			}
		}
	}
	return files
}

// removeStalePIDFiles deletes on the target the PID files that stalePIDFiles
// finds, before the service is started there. Failures are logged, not fatal.
func removeStalePIDFiles(targetClient *ssh.Client, binary *softwaremodel.BinaryMigrationInfo, copied map[string]bool, migrationLogger *Logger) {
	for _, f := range stalePIDFiles(binary, copied) {
		if out, err := runSSHCommand(targetClient, fmt.Sprintf("rm -f -- '%s'", f)); err != nil {
			migrationLogger.Printf(WARN, "Failed to remove PID file %s copied from the source: %s\n", f, out)
			continue
		}
		migrationLogger.Printf(INFO, "Removed PID file %s copied from the source\n", f)
	}
}

// startBinaryService reproduces the source's start mechanism on the target, based
// on the launch provenance collected by cm-honeybee:
//   - systemd-managed  -> copy the original unit file and start it
//   - command-started  -> synthesize a systemd unit from the captured command line
//   - unknown          -> prefer an existing unit if one is found, else synthesize
func startBinaryService(sourceClient, targetClient *ssh.Client, binary *softwaremodel.BinaryMigrationInfo, info *binaryUserInfo, migrationLogger *Logger) error {
	switch binary.LaunchType {
	case "systemd":
		unitPath := binary.SystemdUnitPath
		unitName := binary.SystemdUnitName
		enabled := binary.SystemdEnabled
		if unitPath == "" {
			// Provenance says systemd but no path was captured; locate it on the source.
			unitPath, unitName, enabled = findBinaryServiceFile(sourceClient, binary.Name, migrationLogger)
		}
		if unitPath == "" {
			migrationLogger.Printf(WARN, "LaunchType=systemd but no unit file available for %s; synthesizing one\n", binary.Name)
			return synthesizeAndStartUnit(targetClient, binary, info, migrationLogger)
		}
		return copyAndStartUnit(sourceClient, targetClient, unitPath, unitName, enabled, migrationLogger)

	case "command":
		migrationLogger.Printf(INFO, "Source %s was started by command; synthesizing a systemd unit on target\n", binary.Name)
		return synthesizeAndStartUnit(targetClient, binary, info, migrationLogger)

	default: // "unknown" or empty: prefer an existing unit, otherwise synthesize.
		unitPath, unitName, enabled := findBinaryServiceFile(sourceClient, binary.Name, migrationLogger)
		if unitPath != "" {
			return copyAndStartUnit(sourceClient, targetClient, unitPath, unitName, enabled, migrationLogger)
		}
		migrationLogger.Printf(INFO, "No launch provenance and no unit found for %s; synthesizing a systemd unit\n", binary.Name)
		return synthesizeAndStartUnit(targetClient, binary, info, migrationLogger)
	}
}

// binaryMigrator migrates a legacy software binary (e.g. Tomcat) from the source
// to the target host. It copies the binary, its runtime dependencies, configs and
// data directories, recreates the owning user, applies the relevant environment
// variables and starts the software, reproducing the source's launch mechanism
// (systemd unit copy, or a synthesized systemd unit for command-started software).
// validPackageName reports whether n is a safe OS package name to pass to the
// target's package manager (guards the shell command against injection).
func validPackageName(n string) bool {
	if n == "" {
		return false
	}
	for _, r := range n {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9',
			r == '-', r == '_', r == '.', r == '+':
			// allowed package-name character
		default:
			return false
		}
	}
	return true
}

// sanitizePackageNames returns the unique, valid package names from the list.
func sanitizePackageNames(names []string) []string {
	var out []string
	seen := map[string]bool{}
	for _, n := range names {
		n = strings.TrimSpace(n)
		if !validPackageName(n) || seen[n] {
			continue
		}
		seen[n] = true
		out = append(out, n)
	}
	return out
}

// installRequiredPackages installs, via the target's package manager, the OS
// packages that provide the libraries a migrated binary links against (e.g.
// libpcre2-8 for a source-built Apache). These libraries are not copied from the
// source, so the target must install them to satisfy the binary's runtime
// dependencies. Returns an error the caller treats as non-fatal: the package may
// already be present, or its name may differ on a cross-distro target.
func installRequiredPackages(targetClient *ssh.Client, binary *softwaremodel.BinaryMigrationInfo, migrationLogger *Logger) error {
	pkgs := sanitizePackageNames(binary.RequiredPackages)
	if len(pkgs) == 0 {
		return nil
	}

	systemType, err := getSystemType(targetClient, migrationLogger)
	if err != nil {
		return fmt.Errorf("failed to detect target system type: %v", err)
	}

	var installCmd string
	switch systemType {
	case Debian:
		installCmd = "DEBIAN_FRONTEND=noninteractive apt-get install -y " + strings.Join(pkgs, " ")
	case RHEL:
		if err := checkCommandExists(targetClient, "dnf"); err == nil {
			installCmd = "dnf install -y " + strings.Join(pkgs, " ")
		} else {
			installCmd = "yum install -y " + strings.Join(pkgs, " ")
		}
	default:
		return fmt.Errorf("unsupported target system type for package install: %v", systemType)
	}

	migrationLogger.Printf(INFO, "Installing %d required package(s) for %s: %s\n",
		len(pkgs), binary.Name, strings.Join(pkgs, " "))

	session, err := targetClient.NewSessionWithRetry()
	if err != nil {
		return fmt.Errorf("failed to create SSH session: %v", err)
	}
	defer func() {
		_ = session.Close()
	}()

	output, err := session.CombinedOutput(sudoWrapper(installCmd, targetClient.SSHTarget.Password))
	migrationLogger.Printf(DEBUG, "Package install output: %s\n", string(output))
	if err != nil {
		return fmt.Errorf("package install failed: %s", string(output))
	}

	migrationLogger.Printf(INFO, "Required packages installed for %s\n", binary.Name)
	return nil
}

func binaryMigrator(sourceClient, targetClient *ssh.Client, binary *softwaremodel.BinaryMigrationInfo, uuid string, migrationLogger *Logger) error {
	migrationLogger.Printf(INFO, "Starting binary migration for %s (version: %s)\n", binary.Name, binary.Version)

	// A binary whose install path is an absolute path that does not exist on the
	// source host is not a real host binary: it is almost always a process running
	// inside a container (e.g. the official tomcat/mariadb images expose
	// /usr/local/tomcat, /usr/sbin/mariadbd) that was collected as a host binary in
	// error. There is nothing to copy, and synthesizing a systemd unit whose
	// ExecStart references container-internal paths only produces a service that
	// never starts. Skip it — the actual software is migrated via its container.
	if bp := strings.TrimSpace(binary.BinaryPath); bp != "" && strings.HasPrefix(bp, "/") {
		if remotePathType(sourceClient, bp) == "none" {
			migrationLogger.Printf(WARN, "Binary %s install path %s does not exist on the source host; "+
				"treating it as a container-internal process and skipping host binary migration\n", binary.Name, bp)
			return &skipItemError{reason: fmt.Sprintf("install path %s not present on source host (runs inside a container)", bp)}
		}
	}

	// Wine applications need the Wine runtime on the target. The WINEPREFIX bottle
	// (set as BinaryPath during refinement) is copied like any other path, the
	// WINEPREFIX env is carried through, and the captured `wine ...` command line is
	// reproduced as the service start command.
	if binary.IsWine {
		migrationLogger.Printf(INFO, "%s is a Wine application; installing the Wine runtime on the target\n", binary.Name)
		if err := wineInstaller(targetClient, migrationLogger); err != nil {
			return fmt.Errorf("failed to install Wine runtime: %v", err)
		}
	}

	// Install the OS packages that provide the binary's package-managed shared
	// libraries (e.g. libpcre2 for a source-built Apache). These are not copied
	// from the source, so the target must install them via its package manager to
	// satisfy the binary's runtime dependencies. Non-fatal: a package may already
	// be present, and a real shortfall surfaces when the service is started.
	if err := installRequiredPackages(targetClient, binary, migrationLogger); err != nil {
		migrationLogger.Printf(WARN, "Required package installation issue for %s: %v\n", binary.Name, err)
	}

	// Tracks paths already transferred to avoid re-copying nested configs/data.
	copiedPaths := make(map[string]bool)

	// The application's own paths (install root + data dirs) that should be owned by
	// the runtime user. Shared dependency paths are excluded on purpose.
	var ownedPaths []string

	// A source-built app under /opt or /usr/local (e.g. Apache at
	// /usr/local/apache2) is copied as a whole prefix so apachectl, the loadable
	// modules, the SONAME symlinks and the port-adjusted config all come along.
	// Anything already inside that prefix (deps, configs) is then skipped.
	prefix := selfContainedPrefix(sourceClient, binary.BinaryPath, migrationLogger)

	// 1. Copy runtime dependency paths (e.g. /opt/jdk for Java).
	for _, dep := range binary.NeededLibraries {
		dep = strings.TrimSpace(dep)
		if dep == "" {
			continue
		}
		if !strings.HasPrefix(dep, "/") {
			// A bare SONAME (no absolute path) is expected to be provided by the
			// base system or another dependency; nothing to copy.
			migrationLogger.Printf(DEBUG, "Skipping non-absolute dependency: %s\n", dep)
			continue
		}
		if prefix != "" && (dep == prefix || strings.HasPrefix(dep, prefix+"/")) {
			migrationLogger.Printf(DEBUG, "Dependency %s is inside prefix %s, will be copied with it\n", dep, prefix)
			continue
		}
		if isUnderCopiedPath(copiedPaths, dep) {
			continue
		}
		// A dependency path that does not exist on the source is not fatal: it may
		// be a container-internal path collected in error, or a SONAME provided by
		// the base system. Skip it instead of aborting the whole binary migration.
		if remotePathType(sourceClient, dep) == "none" {
			migrationLogger.Printf(WARN, "Dependency path not found on source, skipping: %s\n", dep)
			continue
		}

		migrationLogger.Printf(INFO, "Copying dependency path: %s\n", dep)
		if err := copyPathWithChunks(sourceClient, targetClient, dep, uuid, migrationLogger); err != nil {
			return fmt.Errorf("failed to copy dependency %s: %v", dep, err)
		}
		copiedPaths[dep] = true
	}

	// 2. Copy the binary path itself (e.g. /opt/tomcat), or the whole install
	// prefix for a self-contained source build.
	if bp := strings.TrimSpace(binary.BinaryPath); bp != "" && strings.HasPrefix(bp, "/") {
		copyTarget := bp
		if prefix != "" && remotePathType(sourceClient, bp) == "file" {
			copyTarget = prefix
			migrationLogger.Printf(INFO, "Binary %s is a self-contained install; copying whole prefix %s\n", bp, prefix)
		}

		if remotePathType(sourceClient, copyTarget) == "none" {
			migrationLogger.Printf(WARN, "Binary path not found on source, skipping copy: %s\n", copyTarget)
		} else {
			migrationLogger.Printf(INFO, "Copying binary path: %s\n", copyTarget)
			if err := copyPathWithChunks(sourceClient, targetClient, copyTarget, uuid, migrationLogger); err != nil {
				return fmt.Errorf("failed to copy binary path %s: %v", copyTarget, err)
			}
			copiedPaths[copyTarget] = true
			ownedPaths = append(ownedPaths, copyTarget)
		}
	}

	// 3. Copy custom config files (skip ones already inside a copied directory).
	for _, cfg := range binary.CustomConfigs {
		cfg = strings.TrimSpace(cfg)
		if cfg == "" || !strings.HasPrefix(cfg, "/") {
			continue
		}
		if isUnderCopiedPath(copiedPaths, cfg) {
			migrationLogger.Printf(INFO, "Config %s already included in a copied directory, skipping\n", cfg)
			continue
		}

		migrationLogger.Printf(INFO, "Copying config: %s\n", cfg)
		switch remotePathType(sourceClient, cfg) {
		case "dir":
			if err := copyPathWithChunks(sourceClient, targetClient, cfg, uuid, migrationLogger); err != nil {
				return fmt.Errorf("failed to copy config directory %s: %v", cfg, err)
			}
		case "file":
			if err := copyFile(sourceClient, targetClient, cfg, migrationLogger); err != nil {
				return fmt.Errorf("failed to copy config file %s: %v", cfg, err)
			}
		default:
			migrationLogger.Printf(WARN, "Config path does not exist on source, skipping: %s\n", cfg)
		}
	}

	// 4. Copy custom data directories (skip ones already inside a copied directory).
	for _, dataPath := range binary.CustomDataPaths {
		dataPath = strings.TrimSpace(dataPath)
		if dataPath == "" || !strings.HasPrefix(dataPath, "/") {
			continue
		}
		if isUnderCopiedPath(copiedPaths, dataPath) {
			migrationLogger.Printf(INFO, "Data path %s already included in a copied directory, skipping\n", dataPath)
			continue
		}

		migrationLogger.Printf(INFO, "Copying data path: %s\n", dataPath)
		if err := copyPathWithChunks(sourceClient, targetClient, dataPath, uuid, migrationLogger); err != nil {
			return fmt.Errorf("failed to copy data path %s: %v", dataPath, err)
		}
		copiedPaths[dataPath] = true
		ownedPaths = append(ownedPaths, dataPath)
	}

	// 5. Recreate the owning user/group on the target (non-fatal on failure).
	userInfo := resolveSourceUser(sourceClient, binary, migrationLogger)
	if err := createBinaryUserOnTarget(targetClient, userInfo, ownedPaths, migrationLogger); err != nil {
		migrationLogger.Printf(WARN, "User creation issue for %s: %v\n", binary.Name, err)
	}

	// 6. Apply application environment variables (non-fatal on failure).
	if err := applyBinaryEnvironment(targetClient, binary, migrationLogger); err != nil {
		migrationLogger.Printf(WARN, "Environment application issue for %s: %v\n", binary.Name, err)
	}

	// 7. Clear PID files that came along with the copied paths.
	removeStalePIDFiles(targetClient, binary, copiedPaths, migrationLogger)

	// 8. Migrate the service definition and start the software.
	if err := startBinaryService(sourceClient, targetClient, binary, userInfo, migrationLogger); err != nil {
		return fmt.Errorf("failed to start binary %s: %v", binary.Name, err)
	}

	migrationLogger.Printf(INFO, "Successfully migrated binary: %s\n", binary.Name)
	return nil
}
