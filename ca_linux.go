//go:build linux

package main

import (
	"bytes"
	"crypto/sha256"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"

	"golang.org/x/sys/unix"
)

func prepareCABundles(env map[string]string, privilegeArgs []string) error {
	resolved := map[string]string{}
	for _, name := range []string{"NODE_EXTRA_CA_CERTS", "SSL_CERT_FILE", "REQUESTS_CA_BUNDLE", "CURL_CA_BUNDLE"} {
		source := env[name]
		if source == "" {
			continue
		}
		if path, ok := resolved[source]; ok {
			env[name] = path
			continue
		}
		args := append(append([]string{}, privilegeArgs...), "/usr/bin/test", "-r", source)
		probe := exec.Command("/usr/bin/setpriv", args...)
		probe.Env = []string{}
		path := source
		if err := probe.Run(); err != nil {
			path, err = publishCABundle(source)
			if err != nil {
				return fmt.Errorf("%s: %w", name, err)
			}
		}
		resolved[source], env[name] = path, path
	}
	return nil
}

func openRegularFile(path string) (*os.File, error) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	file := os.NewFile(uintptr(fd), path)
	info, err := file.Stat()
	if err != nil {
		file.Close()
		return nil, err
	}
	if !info.Mode().IsRegular() {
		file.Close()
		return nil, fmt.Errorf("%q must be a regular file", path)
	}
	return file, nil
}

func publishCABundle(source string) (string, error) {
	file, err := openRegularFile(source)
	if err != nil {
		return "", err
	}
	defer file.Close()

	const maxBundleSize = 1 << 20
	data, err := io.ReadAll(io.LimitReader(file, maxBundleSize+1))
	if err != nil {
		return "", err
	}
	if len(data) > maxBundleSize {
		return "", fmt.Errorf("CA bundle %q exceeds 1 MiB", source)
	}
	var bundle bytes.Buffer
	for len(data) > 0 {
		block, rest := pem.Decode(data)
		if block == nil {
			break
		}
		data = rest
		if block.Type != "CERTIFICATE" {
			continue
		}
		if _, err := x509.ParseCertificate(block.Bytes); err != nil {
			return "", fmt.Errorf("invalid certificate in %q: %w", source, err)
		}
		// Publish only public certificate bytes, never other PEM block types.
		if err := pem.Encode(&bundle, &pem.Block{Type: "CERTIFICATE", Bytes: block.Bytes}); err != nil {
			return "", err
		}
	}
	if bundle.Len() == 0 {
		return "", fmt.Errorf("no certificates found in %q", source)
	}

	dir := filepath.Join(stateDirectory, "ca-bundles")
	if err := rootDirectory(dir); err != nil {
		return "", err
	}
	path := filepath.Join(dir, fmt.Sprintf("%x.pem", sha256.Sum256(bundle.Bytes())))
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		if err := writeAtomic(path, bundle.Bytes(), 0644); err != nil {
			return "", err
		}
	} else if err != nil {
		return "", err
	}
	return path, nil
}
