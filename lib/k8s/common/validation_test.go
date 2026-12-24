package common

import (
	"testing"

	commonmodel "github.com/cloud-barista/cm-grasshopper/pkg/api/rest/model/common"
)

// An unset prefix must land on "backups". A prefix explicitly set to "" keeps backups at
// the bucket root, which is where installs that never ran with force=true put them.
func TestDefaultS3Prefix(t *testing.T) {
	root := ""
	custom := "  team-a/velero  "

	cases := []struct {
		name string
		s3   *commonmodel.S3Access
		want string
	}{
		{"nil access falls back", nil, "backups"},
		{"unset prefix falls back", &commonmodel.S3Access{}, "backups"},
		{"explicit empty prefix means bucket root", &commonmodel.S3Access{Prefix: &root}, ""},
		{"explicit prefix is trimmed", &commonmodel.S3Access{Prefix: &custom}, "team-a/velero"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := DefaultS3Prefix(tc.s3); got != tc.want {
				t.Errorf("DefaultS3Prefix() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestDefaultS3Region(t *testing.T) {
	cases := []struct {
		name string
		s3   *commonmodel.S3Access
		want string
	}{
		{"nil access falls back", nil, "us-east-1"},
		{"unset region falls back", &commonmodel.S3Access{}, "us-east-1"},
		{"blank region falls back", &commonmodel.S3Access{Region: "   "}, "us-east-1"},
		{"explicit region is used", &commonmodel.S3Access{Region: "local"}, "local"},
		{"region is trimmed", &commonmodel.S3Access{Region: " ap-northeast-2 "}, "ap-northeast-2"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := DefaultS3Region(tc.s3); got != tc.want {
				t.Errorf("DefaultS3Region() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestValidateClusterAccess(t *testing.T) {
	tb := &commonmodel.TumblebugK8sRef{NamespaceID: "mig01", K8sClusterID: "k8s-01"}
	hb := &commonmodel.HoneybeeK8sRef{SourceGroupID: "sg-01", ConnectionID: "conn-cp"}
	validKC := "apiVersion: v1\nkind: Config\n"

	cases := []struct {
		name    string
		cluster *commonmodel.ClusterAccess
		wantErr string
	}{
		{"nil cluster", nil, "cluster access is required"},
		{"no source", &commonmodel.ClusterAccess{}, "one of kubeconfig, tumblebug or honeybee cluster reference is required"},
		{"blank kubeconfig only", &commonmodel.ClusterAccess{Kubeconfig: "   "}, "one of kubeconfig, tumblebug or honeybee cluster reference is required"},
		{"kubeconfig only", &commonmodel.ClusterAccess{Kubeconfig: validKC}, ""},
		{"tumblebug only", &commonmodel.ClusterAccess{Tumblebug: tb}, ""},
		{"kubeconfig with tumblebug stays accepted", &commonmodel.ClusterAccess{Kubeconfig: validKC, Tumblebug: tb}, ""},
		{"tumblebug missing ids", &commonmodel.ClusterAccess{Tumblebug: &commonmodel.TumblebugK8sRef{NamespaceID: "mig01"}}, "tumblebug namespaceId and k8sClusterId are required"},
		{"honeybee only", &commonmodel.ClusterAccess{Honeybee: hb}, ""},
		{"honeybee without source group", &commonmodel.ClusterAccess{Honeybee: &commonmodel.HoneybeeK8sRef{ConnectionID: "conn-cp"}}, ""},
		{"honeybee with kubeconfig", &commonmodel.ClusterAccess{Kubeconfig: validKC, Honeybee: hb}, "honeybee cluster reference cannot be combined with kubeconfig or tumblebug"},
		{"honeybee with tumblebug", &commonmodel.ClusterAccess{Tumblebug: tb, Honeybee: hb}, "honeybee cluster reference cannot be combined with kubeconfig or tumblebug"},
		{"honeybee empty connectionId", &commonmodel.ClusterAccess{Honeybee: &commonmodel.HoneybeeK8sRef{SourceGroupID: "sg-01", ConnectionID: "  "}}, "honeybee connectionId is required"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateClusterAccess(tc.cluster)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("ValidateClusterAccess() error = %v, want nil", err)
				}
				return
			}
			if err == nil || err.Error() != tc.wantErr {
				t.Fatalf("ValidateClusterAccess() error = %v, want %q", err, tc.wantErr)
			}
		})
	}
}

// A directly supplied kubeconfig wins over a tumblebug reference without any remote call.
func TestResolveKubeconfig_DirectKubeconfigFirst(t *testing.T) {
	raw := "apiVersion: v1\nkind: Config\n"
	cluster := &commonmodel.ClusterAccess{
		Kubeconfig: raw,
		Tumblebug:  &commonmodel.TumblebugK8sRef{NamespaceID: "mig01", K8sClusterID: "k8s-01"},
	}

	got, err := ResolveKubeconfig(cluster)
	if err != nil {
		t.Fatalf("ResolveKubeconfig() error = %v", err)
	}
	if got != raw {
		t.Fatalf("ResolveKubeconfig() = %q, want %q", got, raw)
	}
}

func TestValidateUntrustedKubeconfig(t *testing.T) {
	cases := []struct {
		name    string
		kc      string
		wantErr bool
	}{
		{
			name: "valid inline kubeconfig",
			kc: `apiVersion: v1
kind: Config
clusters:
- name: c1
  cluster:
    server: https://127.0.0.1:6443
    certificate-authority-data: ZHVtbXk=
users:
- name: u1
  user:
    token: test-token
contexts:
- name: ctx
  context:
    cluster: c1
    user: u1
current-context: ctx
`,
			wantErr: false,
		},
		{
			name: "reject exec plugin",
			kc: `apiVersion: v1
kind: Config
users:
- name: u1
  user:
    exec:
      apiVersion: client.authentication.k8s.io/v1
      command: /bin/sh
`,
			wantErr: true,
		},
		{
			name: "reject auth-provider",
			kc: `apiVersion: v1
kind: Config
users:
- name: u1
  user:
    auth-provider:
      name: gcp
`,
			wantErr: true,
		},
		{
			name: "reject tokenFile",
			kc: `apiVersion: v1
kind: Config
users:
- name: u1
  user:
    tokenFile: /etc/passwd
`,
			wantErr: true,
		},
		{
			name: "reject certificate-authority file",
			kc: `apiVersion: v1
kind: Config
clusters:
- name: c1
  cluster:
    server: https://127.0.0.1:6443
    certificate-authority: /etc/ssl/ca.crt
`,
			wantErr: true,
		},
		{
			name: "reject client-certificate file",
			kc: `apiVersion: v1
kind: Config
users:
- name: u1
  user:
    client-certificate: /etc/ssl/client.crt
`,
			wantErr: true,
		},
		{
			name: "reject client-key file",
			kc: `apiVersion: v1
kind: Config
users:
- name: u1
  user:
    client-key: /etc/ssl/client.key
`,
			wantErr: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateUntrustedKubeconfig(tc.kc)
			if tc.wantErr && err == nil {
				t.Fatalf("ValidateUntrustedKubeconfig() expected error, got nil")
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("ValidateUntrustedKubeconfig() unexpected error: %v", err)
			}
		})
	}
}
