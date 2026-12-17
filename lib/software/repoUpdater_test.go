package software

import (
	"reflect"
	"testing"
)

// Captured from "LC_ALL=C apt update" on ubuntu:22.04 with the unsigned PPA of issue 30.
const issue30 = `
WARNING: apt does not have a stable CLI interface. Use with caution in scripts.

Hit:1 http://security.ubuntu.com/ubuntu jammy-security InRelease
Hit:2 http://archive.ubuntu.com/ubuntu jammy InRelease
Hit:3 http://archive.ubuntu.com/ubuntu jammy-updates InRelease
Hit:4 http://archive.ubuntu.com/ubuntu jammy-backports InRelease
Get:5 https://ppa.launchpadcontent.net/cloud-images/google-cloud/ubuntu jammy InRelease [18.1 kB]
Err:5 https://ppa.launchpadcontent.net/cloud-images/google-cloud/ubuntu jammy InRelease
  The following signatures couldn't be verified because the public key is not available: NO_PUBKEY 5E700FE3D36CFC37
Reading package lists...
W: GPG error: https://ppa.launchpadcontent.net/cloud-images/google-cloud/ubuntu jammy InRelease: The following signatures couldn't be verified because the public key is not available: NO_PUBKEY 5E700FE3D36CFC37
E: The repository 'https://ppa.launchpadcontent.net/cloud-images/google-cloud/ubuntu jammy InRelease' is not signed.
`

func TestUnverifiedAptRepos(t *testing.T) {
	const gcp = "https://ppa.launchpadcontent.net/cloud-images/google-cloud/ubuntu jammy"
	const releaseFile = "E: The repository 'http://example.com/repo focal Release' is not signed.\n"

	cases := []struct {
		name, in string
		want     []string
	}{
		{"issue30", issue30, []string{gcp}},
		{"release-file", releaseFile, []string{"http://example.com/repo focal"}},
		{"gpg-error-release", "W: GPG error: http://example.com/repo focal Release: The following signatures were invalid: EXPKEYSIG ABCDEF\n", []string{"http://example.com/repo focal"}},
		{"two-repos", issue30 + releaseFile, []string{gcp, "http://example.com/repo focal"}},
		{"network-only", "W: Failed to fetch http://archive.ubuntu.com/ubuntu/dists/jammy/InRelease  Temporary failure resolving 'archive.ubuntu.com'\n", nil},
		{"clean", "Hit:1 http://archive.ubuntu.com/ubuntu jammy InRelease\nReading package lists...\n", nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := unverifiedAptRepos(c.in)
			if len(got) == 0 && len(c.want) == 0 {
				return
			}
			if !reflect.DeepEqual(got, c.want) {
				t.Errorf("got %q, want %q", got, c.want)
			}
		})
	}
}

func TestAptUpdateErrors(t *testing.T) {
	const dead = "E: The repository 'http://dead.example.com/repo jammy Release' does not have a Release file."
	const lock = "E: Could not get lock /var/lib/apt/lists/lock. It is held by process 1234 (apt-get)"
	cases := []struct {
		name, in string
		want     []string
	}{
		{"issue30", issue30, nil},
		{"issue30-plus-dead", issue30 + dead + "\n", []string{dead}},
		{"lock", lock + "\n", []string{lock}},
		{"dedup-trim", "  " + lock + "  \n" + lock + "\n", []string{lock}},
		{"clean", "Hit:1 http://archive.ubuntu.com/ubuntu jammy InRelease\nReading package lists...\n", nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := aptUpdateErrors(c.in)
			if len(got) == 0 && len(c.want) == 0 {
				return
			}
			if !reflect.DeepEqual(got, c.want) {
				t.Errorf("got %q, want %q", got, c.want)
			}
		})
	}
}
