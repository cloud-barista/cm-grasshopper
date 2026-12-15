package software

import (
	"reflect"
	"testing"

	softwaremodel "github.com/cloud-barista/cm-grasshopper/smdl"
)

// Tomcat under systemd: the unit's PIDFile= and CATALINA_PID both point into
// /opt/tomcat, which is copied from the source, so the file must be cleared.
func TestStalePIDFilesInsideCopiedPath(t *testing.T) {
	binary := &softwaremodel.BinaryMigrationInfo{
		PIDFile: "/opt/tomcat/temp/tomcat.pid",
		Envs: []string{
			"CATALINA_PID=/opt/tomcat/temp/tomcat.pid",
			"CATALINA_HOME=/opt/tomcat",
			"SYSTEMD_EXEC_PID=812",
		},
	}
	copied := map[string]bool{"/opt/jdk": true, "/opt/tomcat": true}

	got := stalePIDFiles(binary, copied)
	want := []string{"/opt/tomcat/temp/tomcat.pid"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("stalePIDFiles = %v, want %v", got, want)
	}
}

// A PID file outside the copied paths (e.g. /run) was not brought from the
// source, so it is left alone.
func TestStalePIDFilesOutsideCopiedPath(t *testing.T) {
	binary := &softwaremodel.BinaryMigrationInfo{
		PIDFile: "/run/nginx.pid",
		Envs:    []string{"NGINX_PIDFILE=/var/run/nginx.pid"},
	}
	copied := map[string]bool{"/usr/local/nginx": true}

	if got := stalePIDFiles(binary, copied); len(got) != 0 {
		t.Fatalf("stalePIDFiles = %v, want none", got)
	}
}

// The copied root itself, relative paths and paths that would break the shell
// quoting are never returned.
func TestStalePIDFilesRejectsUnsafePaths(t *testing.T) {
	binary := &softwaremodel.BinaryMigrationInfo{
		PIDFile: "/opt/app",
		Envs: []string{
			"APP_PID=temp/app.pid",
			"OTHER_PID_FILE=/opt/app/it's.pid",
			"APP_PIDFILE=/opt/app/run/../run/app.pid",
		},
	}
	copied := map[string]bool{"/opt/app/": true}

	got := stalePIDFiles(binary, copied)
	want := []string{"/opt/app/run/app.pid"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("stalePIDFiles = %v, want %v", got, want)
	}
}
