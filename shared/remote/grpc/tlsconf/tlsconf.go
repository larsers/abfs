// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// Package tlsconf builds the gRPC transport credentials of ABFS clients and servers from
// certificate files, and picks up changes to those files without a restart.
package tlsconf

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"

	"google.golang.org/grpc/credentials"
)

// ServerCredentials returns credentials that present the certificate in certFile, a PEM file with
// the server certificate followed by any intermediate certificates. New connections use a renewed
// certificate at most reload.Interval after it was written.
func ServerCredentials(certFile, keyFile string) (credentials.TransportCredentials, error) {
	// The process may change its directory before the files are read again.
	certFile, err := filepath.Abs(certFile)
	if err != nil {
		return nil, err
	}
	keyFile, err = filepath.Abs(keyFile)
	if err != nil {
		return nil, err
	}
	cert, err := newFileCert(certFile, keyFile)
	if err != nil {
		return nil, err
	}
	return credentials.NewTLS(&tls.Config{
		GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
			return cert.get(), nil
		},
	}), nil
}

// ClientCredentials returns credentials that verify the server at address. They trust the
// certificates in rootCAFile, or the system roots if it is empty. The server certificate must be
// valid for serverName, or for the host in address if serverName is empty.
func ClientCredentials(address, rootCAFile, serverName string) (credentials.TransportCredentials, error) {
	if rootCAFile == "" {
		return credentials.NewTLS(&tls.Config{ServerName: serverName}), nil
	}
	rootCAFile, err := filepath.Abs(rootCAFile)
	if err != nil {
		return nil, err
	}
	if serverName == "" {
		serverName = hostOf(address)
	}
	return newReloadingRootCreds(rootCAFile, serverName)
}

// hostOf returns the host of a host:port address. It returns an empty string for an IPv6 address
// or a target like dns:///host:port, for which gRPC finds the server name itself.
func hostOf(address string) string {
	host, _, err := net.SplitHostPort(address)
	if err != nil || strings.Contains(host, ":") {
		return ""
	}
	return host
}

func loadCertPool(file string) (*x509.CertPool, error) {
	pem, err := os.ReadFile(file)
	if err != nil {
		return nil, fmt.Errorf("failed to read root CA file: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pem) {
		return nil, errors.New("failed to add root CA to pool")
	}
	return pool, nil
}
