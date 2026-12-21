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

package tlsconf

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"log"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/oauth"
	"google.golang.org/grpc/health"
	"google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/metadata"
)

// certFiles are the PEM files of a self-signed certificate, which is also its own root CA.
type certFiles struct{ cert, key string }

func newCertFiles(t *testing.T) certFiles {
	dir := t.TempDir()
	return certFiles{cert: filepath.Join(dir, "tls.crt"), key: filepath.Join(dir, "tls.key")}
}

// write replaces the files with a new certificate and returns its serial number.
func (f certFiles) write(t *testing.T, notBefore, notAfter time.Time, names ...string) *big.Int {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	serial, err := rand.Int(rand.Reader, big.NewInt(1<<62))
	require.NoError(t, err)
	template := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: "abfs test"},
		NotBefore:             notBefore,
		NotAfter:              notAfter,
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	for _, name := range names {
		if ip := net.ParseIP(name); ip != nil {
			template.IPAddresses = append(template.IPAddresses, ip)
		} else {
			template.DNSNames = append(template.DNSNames, name)
		}
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	require.NoError(t, err)
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(f.cert, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0600))
	require.NoError(t, os.WriteFile(f.key, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), 0600))
	return serial
}

func (f certFiles) writeValid(t *testing.T, names ...string) *big.Int {
	t.Helper()
	return f.write(t, time.Now().Add(-time.Hour), time.Now().Add(24*time.Hour), names...)
}

func captureLog(t *testing.T) *bytes.Buffer {
	var buf bytes.Buffer
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	return &buf
}

func TestFileCertReload(t *testing.T) {
	require := require.New(t)
	logs := captureLog(t)
	files := newCertFiles(t)
	first := files.writeValid(t, "localhost")
	cert, err := newFileCert(files.cert, files.key)
	require.NoError(err)
	now := time.Now()
	cert.now = func() time.Time { return now }

	second := files.writeValid(t, "localhost")
	require.Equal(first, cert.get().Leaf.SerialNumber, "read again before the interval")
	now = now.Add(reloadInterval)
	require.Equal(second, cert.get().Leaf.SerialNumber)

	// A certificate without its new key, as in the middle of a renewal.
	oldKey, err := os.ReadFile(files.key)
	require.NoError(err)
	third := files.writeValid(t, "localhost")
	newKey, err := os.ReadFile(files.key)
	require.NoError(err)
	require.NoError(os.WriteFile(files.key, oldKey, 0600))
	for range 3 {
		now = now.Add(reloadInterval)
		require.Equal(second, cert.get().Leaf.SerialNumber)
	}
	require.Equal(1, bytes.Count(logs.Bytes(), []byte("failed to reload")), "the same error is logged once")
	require.NoError(os.WriteFile(files.key, newKey, 0600))
	now = now.Add(reloadInterval)
	require.Equal(third, cert.get().Leaf.SerialNumber)
	require.Contains(logs.String(), "Reloaded TLS certificate")

	require.NoError(os.Remove(files.cert))
	now = now.Add(reloadInterval)
	require.Equal(third, cert.get().Leaf.SerialNumber)
}

func TestReloaderHangingLoad(t *testing.T) {
	require := require.New(t)
	loads := 0
	r, err := newReloader("test", func() (int, error) {
		loads++
		return loads, nil
	})
	require.NoError(err)
	unblock := make(chan struct{})
	r.load = func() (int, error) {
		loads++
		<-unblock
		return loads, nil
	}
	now := time.Now()
	r.now = func() time.Time { return now }

	now = now.Add(reloadInterval)
	start := time.Now()
	require.Equal(1, r.get())
	require.Less(time.Since(start), 5*loadTimeout)
	// The first load still hangs, so there is no second one and no wait.
	now = now.Add(reloadInterval)
	start = time.Now()
	require.Equal(1, r.get())
	require.Less(time.Since(start), loadTimeout)

	close(unblock)
	require.Eventually(func() bool { return r.get() > 1 }, 10*time.Second, time.Millisecond)
}

// The files are found after the process changes its directory, as abfs does for a workspace mount.
func TestCredentialsRelativePath(t *testing.T) {
	require := require.New(t)
	files := newCertFiles(t)
	files.writeValid(t, "127.0.0.1")
	t.Chdir(filepath.Dir(files.cert))
	creds, err := ClientCredentials("127.0.0.1:1", filepath.Base(files.cert), "")
	require.NoError(err)
	roots := creds.(*reloadingRootCreds).roots
	old := roots.get()

	t.Chdir(t.TempDir())
	other := certFiles{cert: filepath.Base(files.cert), key: filepath.Base(files.key)}
	other.writeValid(t, "127.0.0.1")
	roots.now = func() time.Time { return time.Now().Add(reloadInterval) }
	require.True(old.Equal(roots.get()), "read a file from the new directory")
}

func TestFileCertExpiry(t *testing.T) {
	now := time.Now()
	for _, tc := range []struct {
		name                string
		notBefore, notAfter time.Time
		want                string
	}{
		{"valid", now.Add(-70 * time.Hour), now.Add(30 * time.Hour), ""},
		{"expires soon", now.Add(-80 * time.Hour), now.Add(20 * time.Hour), "expires at"},
		// Works behind a proxy that does not check the certificate, so it must not stop the server.
		{"expired", now.Add(-80 * time.Hour), now.Add(-time.Hour), "expired at"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			logs := captureLog(t)
			files := newCertFiles(t)
			files.write(t, tc.notBefore, tc.notAfter, "localhost")
			cert, err := newFileCert(files.cert, files.key)
			require.NoError(err)
			require.NotNil(cert.get())
			if tc.want == "" {
				require.Empty(logs.String())
				return
			}
			require.Equal(1, bytes.Count(logs.Bytes(), []byte(tc.want)), logs.String())
		})
	}
}

func TestFileCertExpiresWhileInUse(t *testing.T) {
	require := require.New(t)
	logs := captureLog(t)
	files := newCertFiles(t)
	now := time.Now()
	files.write(t, now.Add(-24*time.Hour), now.Add(time.Hour), "localhost")
	cert, err := newFileCert(files.cert, files.key)
	require.NoError(err)
	require.Contains(logs.String(), "expires at")
	require.NotContains(logs.String(), "expired at")
	cert.now = func() time.Time { return now.Add(2 * time.Hour) }
	cert.get()
	require.Contains(logs.String(), "expired at")
}

func TestCredentialsFileErrors(t *testing.T) {
	require := require.New(t)
	missing := filepath.Join(t.TempDir(), "missing")
	_, err := ServerCredentials(missing, missing)
	require.ErrorIs(err, os.ErrNotExist)
	_, err = ClientCredentials("localhost:1", missing, "")
	require.ErrorIs(err, os.ErrNotExist)

	empty := filepath.Join(t.TempDir(), "empty")
	require.NoError(os.WriteFile(empty, nil, 0600))
	_, err = ClientCredentials("localhost:1", empty, "")
	require.ErrorContains(err, "failed to add root CA to pool")
}

// serve starts a health server with TLS on address. It returns its address and a function that
// returns the :authority of the last call.
func serve(t *testing.T, address string, files certFiles) (string, func() string) {
	t.Helper()
	creds, err := ServerCredentials(files.cert, files.key)
	require.NoError(t, err)
	lis, err := net.Listen("tcp", address)
	if err != nil {
		t.Skipf("can't listen on %s: %v", address, err)
	}
	authority := make(chan string, 1)
	s := grpc.NewServer(grpc.Creds(creds), grpc.UnaryInterceptor(
		func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
			md, _ := metadata.FromIncomingContext(ctx)
			authority <- md.Get(":authority")[0]
			return handler(ctx, req)
		}))
	grpc_health_v1.RegisterHealthServer(s, health.NewServer())
	go func() { _ = s.Serve(lis) }()
	t.Cleanup(s.Stop)
	return lis.Addr().String(), func() string { return <-authority }
}

func check(t *testing.T, address string, creds credentials.TransportCredentials, opts ...grpc.DialOption) error {
	t.Helper()
	conn, err := grpc.NewClient(address, append(opts, grpc.WithTransportCredentials(creds))...)
	require.NoError(t, err)
	defer func() { require.NoError(t, conn.Close()) }()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, err = grpc_health_v1.NewHealthClient(conn).Check(ctx, &grpc_health_v1.HealthCheckRequest{})
	return err
}

func TestClientServerName(t *testing.T) {
	files := newCertFiles(t)
	files.writeValid(t, "127.0.0.1", "::1", "abfs.example")
	address, authority := serve(t, "127.0.0.1:0", files)

	for _, tc := range []struct {
		name, target, serverName, wantAuthority, wantErr string
	}{
		// The authority without a port is what a proxy may route on.
		{name: "host and port", target: address, wantAuthority: "127.0.0.1"},
		{name: "target with a scheme", target: "dns:///" + address, wantAuthority: address},
		{name: "server name", target: address, serverName: "abfs.example", wantAuthority: "abfs.example"},
		{name: "wrong server name", target: address, serverName: "other.example", wantErr: "not other.example"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			creds, err := ClientCredentials(tc.target, files.cert, tc.serverName)
			require.NoError(t, err)
			err = check(t, tc.target, creds)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.wantAuthority, authority())
		})
	}

	t.Run("auth token", func(t *testing.T) {
		creds, err := ClientCredentials(address, files.cert, "")
		require.NoError(t, err)
		// These credentials refuse a connection that is not secure.
		token := oauth.TokenSource{TokenSource: oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "token"})}
		require.NoError(t, check(t, address, creds, grpc.WithPerRPCCredentials(token)))
		authority()
	})

	t.Run("system roots", func(t *testing.T) {
		creds, err := ClientCredentials(address, "", "")
		require.NoError(t, err)
		require.ErrorContains(t, check(t, address, creds), "certificate")
	})

	t.Run("IPv6", func(t *testing.T) {
		address, _ := serve(t, "[::1]:0", files)
		creds, err := ClientCredentials(address, files.cert, "")
		require.NoError(t, err)
		require.NoError(t, check(t, address, creds))
	})
}

func TestHostOf(t *testing.T) {
	for address, want := range map[string]string{
		"abfs.example:50051":        "abfs.example",
		"10.0.0.1:50051":            "10.0.0.1",
		":50051":                    "",
		"abfs.example":              "",
		"[::1]:50051":               "",
		"dns:///abfs.example:50051": "",
	} {
		require.Equal(t, want, hostOf(address), address)
	}
}

func TestClientRootReload(t *testing.T) {
	require := require.New(t)
	oldFiles, newFiles := newCertFiles(t), newCertFiles(t)
	oldFiles.writeValid(t, "127.0.0.1")
	newFiles.writeValid(t, "127.0.0.1")
	address, _ := serve(t, "127.0.0.1:0", newFiles)

	creds, err := ClientCredentials(address, oldFiles.cert, "")
	require.NoError(err)
	// A clone must see the change too.
	clone := creds.Clone()
	require.ErrorContains(check(t, address, clone), "certificate")

	pem, err := os.ReadFile(newFiles.cert)
	require.NoError(err)
	require.NoError(os.WriteFile(oldFiles.cert, pem, 0600))
	creds.(*reloadingRootCreds).roots.now = func() time.Time { return time.Now().Add(reloadInterval) }
	require.NoError(check(t, address, clone))
}

func TestServerCredentialsWithoutServerName(t *testing.T) {
	files := newCertFiles(t)
	files.writeValid(t, "abfs.example")
	address, _ := serve(t, "127.0.0.1:0", files)
	// A client that connects by IP address sends no server name.
	conn, err := tls.Dial("tcp", address, &tls.Config{InsecureSkipVerify: true, NextProtos: []string{"h2"}})
	require.NoError(t, err)
	require.NoError(t, conn.Close())
}
