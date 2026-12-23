package docker

import (
	"archive/tar"
	"context"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"time"

	"github.com/containerd/errdefs"
)

const (
	computerCAContainerPath = "/home/agentcomputer/.config/agentcomputer-computer/tls/ca.crt"
	computerCustomTLSPath   = "/etc/desktop/tls/tls.crt"
	computerCAName          = "ca.crt"
	computerCAMaxBytes      = 1 << 16
)

// Docker health passes only after the entrypoint has generated and validated TLS.
func (p *ContainerPool) exportComputerCA(ctx context.Context, mc *ManagedContainer) error {
	p.mu.RLock()
	stateDir := p.cfg.StateDir
	skip := stateDir == "" || mc.caExported
	customTLSMount := false
	for _, volume := range p.cfg.Policy.Volumes {
		switch filepath.Clean(volume.ContainerPath) {
		case "/etc/desktop/tls", "/etc/desktop/tls/tls.crt", "/etc/desktop/tls/tls.key":
			customTLSMount = true
		}
	}
	p.mu.RUnlock()
	if skip {
		return nil
	}
	if customTLSMount {
		inspectCtx, cancel := context.WithTimeout(ctx, cleanupTimeout)
		stream, _, err := p.cli.CopyFromContainer(inspectCtx, mc.ID, computerCustomTLSPath)
		if err == nil {
			_ = stream.Close()
			cancel()
			return ctx.Err()
		}
		cancel()
		if !errdefs.IsNotFound(err) {
			return fmt.Errorf("inspect custom TLS certificate: %w", err)
		}
	}
	path := filepath.Join(stateDir, computerCAName)
	certificate, err := readComputerCA(ctx, p.cli, mc.ID)
	if err != nil {
		return fmt.Errorf("read computer CA: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := writeComputerCA(path, certificate); err != nil {
		return fmt.Errorf("publish computer CA: %w", err)
	}
	p.mu.Lock()
	mc.caExported = true
	p.mu.Unlock()
	log.Printf("[pool] event=export_ca container=%s status=ok path=%s", mc.ID, path)
	return nil
}

// removeComputerCA drops a copy that no longer belongs to any computer, so a
// stale certificate cannot pass for the current one.
func (p *ContainerPool) removeComputerCA() {
	p.mu.RLock()
	stateDir := p.cfg.StateDir
	p.mu.RUnlock()
	if stateDir == "" {
		return
	}
	if err := os.Remove(filepath.Join(stateDir, computerCAName)); err != nil && !os.IsNotExist(err) {
		log.Printf("[pool] event=export_ca status=stale_copy_retained error=%q", err)
	}
}

func readComputerCA(ctx context.Context, cli dockerAPI, id string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, cleanupTimeout)
	defer cancel()
	stream, _, err := cli.CopyFromContainer(ctx, id, computerCAContainerPath)
	if err != nil {
		return nil, err
	}
	defer stream.Close()
	reader := tar.NewReader(stream)
	for {
		header, err := reader.Next()
		if err == io.EOF {
			return nil, fmt.Errorf("%s is missing from the archive", computerCAContainerPath)
		}
		if err != nil {
			return nil, err
		}
		if header.Typeflag != tar.TypeReg {
			continue
		}
		if header.Size <= 0 || header.Size > computerCAMaxBytes {
			return nil, fmt.Errorf("%s has an invalid size", computerCAContainerPath)
		}
		data, err := io.ReadAll(io.LimitReader(reader, computerCAMaxBytes))
		if err != nil {
			return nil, err
		}
		return validateComputerCA(data)
	}
}

func validateComputerCA(data []byte) ([]byte, error) {
	block, rest := pem.Decode(data)
	if block == nil || block.Type != "CERTIFICATE" || len(block.Headers) != 0 {
		return nil, fmt.Errorf("CA certificate is not a single PEM certificate")
	}
	if len(trimPEMPadding(rest)) != 0 {
		return nil, fmt.Errorf("CA certificate carries trailing PEM data")
	}
	certificate, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("parse CA certificate: %w", err)
	}
	if !certificate.IsCA {
		return nil, fmt.Errorf("CA certificate is not a certificate authority")
	}
	if time.Now().After(certificate.NotAfter) {
		return nil, fmt.Errorf("CA certificate expired on %s", certificate.NotAfter.UTC().Format(time.RFC3339))
	}
	return pem.EncodeToMemory(block), nil
}

func trimPEMPadding(data []byte) []byte {
	for len(data) > 0 {
		switch data[0] {
		case '\n', '\r', '\t', ' ':
			data = data[1:]
		default:
			return data
		}
	}
	return data
}

func writeComputerCA(path string, certificate []byte) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".ca-crt-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if err := tmp.Chmod(0644); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(certificate); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	directory, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer directory.Close()
	return directory.Sync()
}
