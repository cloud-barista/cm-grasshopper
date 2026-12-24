package common

import (
	"encoding/base64"
	"errors"
	"fmt"
	"strings"

	"github.com/cloud-barista/cm-grasshopper/lib/k8s/honeybee"
	"github.com/cloud-barista/cm-grasshopper/lib/k8s/tumblebug"
	commonmodel "github.com/cloud-barista/cm-grasshopper/pkg/api/rest/model/common"
	"k8s.io/client-go/tools/clientcmd"
)

// DefaultS3RegionName is the fallback SigV4 signing region. Stores that validate a
// different region name must set S3Access.Region explicitly.
const DefaultS3RegionName = "us-east-1"

// DefaultS3PrefixName is the fallback bucket key prefix for velero backups.
const DefaultS3PrefixName = "backups"

func DecodeKubeconfig(value string) (string, error) {
	if value == "" {
		return "", errors.New("kubeconfig is required")
	}

	decoded, err := base64.StdEncoding.DecodeString(value)
	if err == nil && strings.TrimSpace(string(decoded)) != "" {
		return string(decoded), nil
	}

	return value, nil
}

func DefaultNamespace(cluster *commonmodel.ClusterAccess, fallback string) string {
	if cluster == nil || strings.TrimSpace(cluster.Namespace) == "" {
		return fallback
	}
	return cluster.Namespace
}

// ValidateUntrustedKubeconfig rejects exec plugins, auth providers, and host file references in untrusted kubeconfigs.
func ValidateUntrustedKubeconfig(raw string) error {
	decoded, err := DecodeKubeconfig(raw)
	if err != nil {
		return err
	}

	cfg, err := clientcmd.Load([]byte(decoded))
	if err != nil {
		return fmt.Errorf("invalid kubeconfig: %w", err)
	}

	for name, authInfo := range cfg.AuthInfos {
		if authInfo == nil {
			continue
		}
		if authInfo.Exec != nil {
			return fmt.Errorf("kubeconfig user %q must not use exec auth plugin", name)
		}
		if authInfo.AuthProvider != nil {
			return fmt.Errorf("kubeconfig user %q must not use auth-provider", name)
		}
		if authInfo.TokenFile != "" {
			return fmt.Errorf("kubeconfig user %q must not reference tokenFile", name)
		}
		if authInfo.ClientCertificate != "" {
			return fmt.Errorf("kubeconfig user %q must not reference client-certificate file", name)
		}
		if authInfo.ClientKey != "" {
			return fmt.Errorf("kubeconfig user %q must not reference client-key file", name)
		}
	}

	for name, cluster := range cfg.Clusters {
		if cluster == nil {
			continue
		}
		if cluster.CertificateAuthority != "" {
			return fmt.Errorf("kubeconfig cluster %q must not reference certificate-authority file", name)
		}
	}

	return nil
}

func ValidateClusterAccess(cluster *commonmodel.ClusterAccess) error {
	if cluster == nil {
		return errors.New("cluster access is required")
	}
	hasKubeconfig := strings.TrimSpace(cluster.Kubeconfig) != ""
	if !hasKubeconfig && cluster.Tumblebug == nil && cluster.Honeybee == nil {
		return errors.New("one of kubeconfig, tumblebug or honeybee cluster reference is required")
	}
	// kubeconfig together with tumblebug is accepted for backward compatibility (kubeconfig wins),
	// but honeybee must be the only source.
	if cluster.Honeybee != nil && (hasKubeconfig || cluster.Tumblebug != nil) {
		return errors.New("honeybee cluster reference cannot be combined with kubeconfig or tumblebug")
	}
	if hasKubeconfig {
		if err := ValidateUntrustedKubeconfig(cluster.Kubeconfig); err != nil {
			return err
		}
	}
	if cluster.Tumblebug != nil {
		if strings.TrimSpace(cluster.Tumblebug.NamespaceID) == "" ||
			strings.TrimSpace(cluster.Tumblebug.K8sClusterID) == "" {
			return errors.New("tumblebug namespaceId and k8sClusterId are required")
		}
	}
	if cluster.Honeybee != nil {
		if strings.TrimSpace(cluster.Honeybee.ConnectionID) == "" {
			return errors.New("honeybee connectionId is required")
		}
	}
	return nil
}

// ResolveKubeconfig returns the effective kubeconfig for a cluster: the directly supplied
// kubeconfig when present, otherwise one resolved from cb-tumblebug (with exec-plugin CSPs
// rewritten to a self-contained token-broker form), otherwise one fetched from a cm-honeybee
// connection.
func ResolveKubeconfig(cluster *commonmodel.ClusterAccess) (string, error) {
	if err := ValidateClusterAccess(cluster); err != nil {
		return "", err
	}
	if strings.TrimSpace(cluster.Kubeconfig) != "" {
		return DecodeKubeconfig(cluster.Kubeconfig)
	}
	if cluster.Tumblebug != nil {
		return tumblebug.ResolveKubeconfig(cluster.Tumblebug.NamespaceID, cluster.Tumblebug.K8sClusterID)
	}
	kc, err := honeybee.ResolveKubeconfig(cluster.Honeybee.ConnectionID)
	if err != nil {
		return "", err
	}
	if err := ValidateUntrustedKubeconfig(kc); err != nil {
		return "", err
	}
	return kc, nil
}

func ValidateS3Access(s3 *commonmodel.S3Access) error {
	if s3 == nil {
		return errors.New("s3 access is required")
	}
	if strings.TrimSpace(s3.Endpoint) == "" {
		return errors.New("s3 endpoint is required")
	}
	if strings.TrimSpace(s3.AccessKey) == "" {
		return errors.New("s3 accessKey is required")
	}
	if strings.TrimSpace(s3.SecretKey) == "" {
		return errors.New("s3 secretKey is required")
	}

	_, _, err := NormalizeS3Endpoint(s3)
	if err != nil {
		return err
	}

	return nil
}

func NormalizeS3Endpoint(s3 *commonmodel.S3Access) (string, bool, error) {
	if s3 == nil {
		return "", false, errors.New("s3 access is required")
	}

	rawEndpoint := strings.TrimSpace(s3.Endpoint)
	if rawEndpoint == "" {
		return "", false, errors.New("s3 endpoint is required")
	}

	if strings.Contains(rawEndpoint, "://") {
		return "", false, errors.New("s3 endpoint must not include scheme; use host[:port] only and set useSSL separately")
	}

	if strings.ContainsAny(rawEndpoint, "/?#") {
		return "", false, errors.New("s3 endpoint must not include path, query string, or fragment")
	}

	normalized := strings.TrimSuffix(rawEndpoint, "/")
	if normalized == "" {
		return "", false, errors.New("s3 endpoint is required")
	}

	return normalized, s3.UseSSL, nil
}

func BuildS3URL(s3 *commonmodel.S3Access) (string, error) {
	endpoint, useSSL, err := NormalizeS3Endpoint(s3)
	if err != nil {
		return "", err
	}

	scheme := "http"
	if useSSL {
		scheme = "https"
	}

	return fmt.Sprintf("%s://%s", scheme, endpoint), nil
}

func DefaultS3Prefix(s3 *commonmodel.S3Access) string {
	if s3 == nil || s3.Prefix == nil {
		return DefaultS3PrefixName
	}

	return strings.TrimSpace(*s3.Prefix)
}

func DefaultS3Region(s3 *commonmodel.S3Access) string {
	if s3 == nil || strings.TrimSpace(s3.Region) == "" {
		return DefaultS3RegionName
	}

	return strings.TrimSpace(s3.Region)
}

func DefaultS3Bucket(s3 *commonmodel.S3Access, fallback string) string {
	if s3 == nil || strings.TrimSpace(s3.Bucket) == "" {
		return fallback
	}

	return strings.TrimSpace(s3.Bucket)
}
