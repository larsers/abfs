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

package login

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2"
	"golang.org/x/sys/unix"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/google/abfs/shared/cmd"
	"github.com/google/abfs/shared/instance"
	"github.com/google/abfs/shared/oidclogin"
	abfsgrpc "github.com/google/abfs/shared/remote/grpc"
	pb "github.com/google/abfs/shared/remote/grpc/proto"
)

func kim(roles ...string) func(context.Context, string) (*caller, error) {
	return func(context.Context, string) (*caller, error) {
		return &caller{Email: "kim@example.com", EmailVerified: true, Roles: roles}, nil
	}
}

// newFlow returns a login on a free port, and its output. The browser logs in by itself.
func newFlow(t *testing.T, s *loginService) (*flow, *bytes.Buffer) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = l.Close() })
	out := new(bytes.Buffer)
	return &flow{
		issuer:      s.URL,
		clientID:    testClientID,
		file:        filepath.Join(t.TempDir(), "login.json"),
		commandLine: (&instance.Instance{Name: "work"}).CommandLine,
		port:        l.Addr().(*net.TCPAddr).Port,
		listeners:   []net.Listener{l},
		openBrowser: func(loginURL string) bool {
			go s.logIn(loginURL, true)
			return true
		},
		whoAmI:  kim(),
		timeout: time.Minute,
		out:     out,
	}, out
}

// useTerminal lets the user type what input returns for the login page, and takes the port away.
func useTerminal(f *flow, input func(loginURL string) string) (restored *bool) {
	restored = new(bool)
	typed := make(chan string, 1)
	f.listeners = nil
	f.listenErr = errors.New("address already in use")
	f.openBrowser = func(loginURL string) bool {
		typed <- input(loginURL)
		return false
	}
	f.openTerminal = func() (*terminal, error) {
		return &terminal{input: strings.NewReader(<-typed), restore: func() { *restored = true }}, nil
	}
	return restored
}

func requireNoSecrets(t *testing.T, s *loginService, text string) {
	for _, secret := range []string{testCode, testRefreshToken, "secret-access-token"} {
		require.NotContains(t, text, secret)
	}
	if s.idToken != "" {
		require.NotContains(t, text, s.idToken)
	}
}

func TestLogin_Browser(t *testing.T) {
	require := require.New(t)
	s := newLoginService(t)
	f, out := newFlow(t, s)
	f.whoAmI = kim("writer", "ci")
	page := make(chan string, 1)
	f.openBrowser = func(loginURL string) bool {
		go func() {
			_, text := s.logIn(loginURL, true)
			page <- text
		}()
		return true
	}
	start := time.Now()
	require.NoError(f.run(context.Background()))

	require.Contains(<-page, "Go back to the terminal")
	require.True(strings.HasSuffix(out.String(), "\nLogged in as kim@example.com (roles: writer, ci)\n"), out.String())
	requireNoSecrets(t, s, out.String())

	redirectURL := fmt.Sprintf("http://localhost:%d/", f.port)
	require.Equal(redirectURL, s.authorize.Get("redirect_uri"))
	require.Equal("openid email offline_access", s.authorize.Get("scope"))
	require.Equal("S256", s.authorize.Get("code_challenge_method"))
	require.Equal(testClientID, s.token.Get("client_id"))
	require.Equal(redirectURL, s.token.Get("redirect_uri"))
	require.Empty(s.tokenHeader.Get("Authorization"))

	login, err := oidclogin.Read(f.file)
	require.NoError(err)
	require.Equal(s.URL, login.Issuer)
	require.Equal(testClientID, login.ClientID)
	require.Equal(testRefreshToken, login.RefreshToken)
	require.Equal(s.idToken, login.IDToken)
	require.WithinDuration(start, login.Received, time.Minute)
}

func TestLogin_PastedAddress(t *testing.T) {
	require := require.New(t)
	s := newLoginService(t)
	f, out := newFlow(t, s)
	restored := useTerminal(f, func(loginURL string) string {
		address, _ := s.logIn(loginURL, false)
		return strings.Join([]string{
			"",
			"hello",
			loginURL,
			strings.Replace(address, "state=", "state=other", 1),
			// Some login services add long parameters.
			"  " + address + "&session=" + strings.Repeat("x", 10000) + "#end",
		}, "\n") + "\n"
	})
	require.NoError(f.run(context.Background()))

	require.True(*restored)
	require.Equal(2, strings.Count(out.String(), "This is not the address of the page after the login."))
	require.Equal(1, strings.Count(out.String(), "This address is from another login."))
	require.Contains(out.String(), "Logged in as kim@example.com\n")
	requireNoSecrets(t, s, out.String())
	login, err := oidclogin.Read(f.file)
	require.NoError(err)
	require.Equal(s.idToken, login.IDToken)
}

func TestLogin_StrayRequests(t *testing.T) {
	require := require.New(t)
	s := newLoginService(t)
	f, out := newFlow(t, s)
	f.openBrowser = func(loginURL string) bool {
		go func() {
			base := f.redirectURL()
			for path, want := range map[string]int{
				"":                          http.StatusBadRequest,
				"?code=other&state=other":   http.StatusBadRequest,
				"?error=other&state=other":  http.StatusBadRequest,
				"?code=other":               http.StatusBadRequest,
				"favicon.ico?code=&state=1": http.StatusNotFound,
			} {
				if code, _ := get(t, base+path); code != want {
					t.Errorf("GET /%s returned %d, want %d", path, code, want)
				}
			}
			resp, err := http.Post(base, "text/plain", nil)
			if err != nil {
				t.Error(err)
			} else {
				resp.Body.Close()
				if resp.StatusCode != http.StatusMethodNotAllowed {
					t.Errorf("POST / returned %d", resp.StatusCode)
				}
			}
			s.logIn(loginURL, true)
		}()
		return true
	}
	require.NoError(f.run(context.Background()))
	require.Contains(out.String(), "Logged in as kim@example.com\n")
}

func TestLogin_Failures(t *testing.T) {
	refused := func(context.Context, string) (*caller, error) {
		return nil, status.Error(codes.Unauthenticated, "invalid token: unknown issuer")
	}
	tests := []struct {
		name   string
		change func(s *loginService, f *flow)
		want   []string
	}{
		{"service refuses the user", func(s *loginService, f *flow) { s.authorizeError = "access_denied" },
			[]string{"access_denied: The user said [31m no", `Run "abfs --instance work login" to try again`}},
		{"service refuses the code", func(s *loginService, f *flow) { s.tokenError = "invalid_client" },
			[]string{"gave no token: invalid_client: Bad code ..."}},
		{"no ID token", func(s *loginService, f *flow) { s.noIDToken = true }, []string{"gave no ID token"}},
		{"token of another login", func(s *loginService, f *flow) {
			s.changeClaims = func(claims map[string]any) { claims["nonce"] = "other" }
		}, []string{"belongs to another login"}},
		{"token without nonce", func(s *loginService, f *flow) {
			s.changeClaims = func(claims map[string]any) { delete(claims, "nonce") }
		}, []string{"belongs to another login"}},
		{"token for another application", func(s *loginService, f *flow) {
			s.changeClaims = func(claims map[string]any) { claims["aud"] = "other" }
		}, []string{"can't be used", "oidc-client-id"}},
		{"no email", func(s *loginService, f *flow) {
			s.changeClaims = func(claims map[string]any) { delete(claims, "email") }
		}, []string{"gave no email address"}},
		{"server refuses the login", func(s *loginService, f *flow) { f.whoAmI = refused },
			[]string{"refused the login of kim@example.com: invalid token: unknown issuer", "was not saved"}},
		{"wrong issuer", func(s *loginService, f *flow) { f.issuer = s.URL + "/other" }, []string{"Can't use the login service", "oidc-issuer"}},
		{"nobody logs in", func(s *loginService, f *flow) {
			f.openBrowser = func(string) bool { return false }
			f.timeout = 10 * time.Millisecond
		}, []string{"No login came", "redirect address"}},
		{"input ends without a port", func(s *loginService, f *flow) {
			useTerminal(f, func(string) string { return "\x04" })
		}, []string{"The input ended"}},
		{"no port and no terminal", func(s *loginService, f *flow) {
			f.listeners, f.listenErr = nil, errors.New("address already in use")
		}, []string{"address already in use", "no terminal"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newLoginService(t)
			f, out := newFlow(t, s)
			old := &oidclogin.Login{Issuer: s.URL, ClientID: testClientID, RefreshToken: "old", IDToken: "old", Received: time.Now()}
			require.NoError(t, oidclogin.Save(context.Background(), f.file, old))
			tt.change(s, f)

			err := f.run(context.Background())
			for _, want := range tt.want {
				require.ErrorContains(t, err, want)
			}
			requireNoSecrets(t, s, out.String()+err.Error())
			login, err := oidclogin.Read(f.file)
			require.NoError(t, err)
			require.Equal(t, "old", login.IDToken)
		})
	}
}

func TestLogin_SavedWithNote(t *testing.T) {
	tests := []struct {
		name   string
		change func(s *loginService, f *flow)
		want   string
	}{
		{"server is away", func(s *loginService, f *flow) {
			f.whoAmI = func(context.Context, string) (*caller, error) {
				return nil, status.Error(codes.Unavailable, "no route")
			}
		}, "The login is saved, but the ABFS server did not confirm it: no route\n"},
		{"server does not ask for logins", func(s *loginService, f *flow) {
			f.whoAmI = func(context.Context, string) (*caller, error) { return &caller{Email: "unknown"}, nil }
		}, "The ABFS server does not ask for a login yet"},
		{"no refresh token", func(s *loginService, f *flow) { s.noRefreshToken = true }, "gave no refresh token, so this login ends at "},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newLoginService(t)
			f, out := newFlow(t, s)
			tt.change(s, f)
			require.NoError(t, f.run(context.Background()))
			require.Contains(t, out.String(), tt.want)
			require.Contains(t, out.String(), "\nLogged in as kim@example.com\n")
			login, err := oidclogin.Read(f.file)
			require.NoError(t, err)
			require.Equal(t, s.idToken, login.IDToken)
		})
	}
}

func TestLogin_Cancel(t *testing.T) {
	f, _ := newFlow(t, newLoginService(t))
	restored := useTerminal(f, func(string) string { return "" })
	input, w := io.Pipe()
	defer w.Close()
	ctx, cancel := context.WithCancel(context.Background())
	f.openTerminal = func() (*terminal, error) {
		cancel()
		return &terminal{input: input, restore: func() { *restored = true }}, nil
	}
	require.ErrorIs(t, f.run(ctx), context.Canceled)
	require.True(t, *restored)
}

func TestListen_PortInUse(t *testing.T) {
	for _, address := range []string{"127.0.0.1:0", "[::1]:0"} {
		t.Run(address, func(t *testing.T) {
			other, err := net.Listen("tcp", address)
			if err != nil {
				t.Skipf("no %s: %v", address, err)
			}
			defer other.Close()
			listeners, err := listen(other.Addr().(*net.TCPAddr).Port)
			require.ErrorIs(t, err, unix.EADDRINUSE)
			require.Empty(t, listeners)
		})
	}
}

func TestReadLines(t *testing.T) {
	var lines []string
	for line := range readLines(context.Background(), strings.NewReader("abd\x7fc\r\n\nxyz\x15one\b\b\b\b\btwo\nend\x04ignored\n")) {
		lines = append(lines, line)
	}
	require.Equal(t, []string{"abc", "two", "end"}, lines)
}

func TestTerminal_LongLine(t *testing.T) {
	require := require.New(t)
	ptmx, err := os.OpenFile("/dev/ptmx", os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Skipf("no pseudo terminal: %v", err)
	}
	defer ptmx.Close()
	require.NoError(unix.IoctlSetPointerInt(int(ptmx.Fd()), unix.TIOCSPTLCK, 0))
	n, err := unix.IoctlGetInt(int(ptmx.Fd()), unix.TIOCGPTN)
	require.NoError(err)
	tty, err := os.OpenFile(fmt.Sprintf("/dev/pts/%d", n), os.O_RDWR|unix.O_NOCTTY, 0)
	require.NoError(err)
	defer tty.Close()
	before, err := unix.IoctlGetTermios(int(tty.Fd()), unix.TCGETS)
	require.NoError(err)

	term, err := newTerminal(tty)
	require.NoError(err)
	// The terminal echoes the text, and somebody has to read that.
	go func() { _, _ = io.Copy(io.Discard, ptmx) }()
	long := strings.Repeat("x", 6000)
	go func() { _, _ = ptmx.WriteString(long + "\n") }()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	select {
	case line := <-readLines(ctx, term.input):
		require.Equal(long, line)
	case <-time.After(10 * time.Second):
		require.Fail("no line from the terminal")
	}

	term.restore()
	after, err := unix.IoctlGetTermios(int(tty.Fd()), unix.TCGETS)
	require.NoError(err)
	require.Equal(before, after)
}

func TestCheckSettings(t *testing.T) {
	dir := t.TempDir()
	tests := []struct {
		name   string
		dir    string
		config instance.Config
		want   string
	}{
		{"complete", dir, instance.Config{AuthType: instance.AuthTypeOIDC, OIDCIssuer: "https://login.example.com", OIDCClientID: "id"}, ""},
		{"no instance", filepath.Join(dir, "missing"), instance.Config{AuthType: instance.AuthTypeNone}, `Run "abfs --instance work init" first`},
		{"no login service", dir, instance.Config{AuthType: instance.AuthTypeNone}, "abfs --instance work --auth-type oidc --oidc-issuer"},
		{"Google account", dir, instance.Config{AuthType: instance.AuthTypeGCPUser}, "gcloud auth application-default login"},
		{"service account", dir, instance.Config{AuthType: instance.AuthTypeGCPSA}, "service account"},
		{"no issuer", dir, instance.Config{AuthType: instance.AuthTypeOIDC, OIDCClientID: "id"}, "--oidc-issuer <value> config -w"},
		{"no client ID", dir, instance.Config{AuthType: instance.AuthTypeOIDC, OIDCIssuer: "https://login.example.com"}, "--oidc-client-id <value> config -w"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := checkSettings(&instance.Instance{Name: "work", Dir: tt.dir, Config: &tt.config})
			if tt.want == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tt.want)
			}
		})
	}
}

// whoAmIServer keeps the token of the last call.
type whoAmIServer struct {
	pb.UnimplementedABFSServer
	authorization []string
	err           error
}

func (s *whoAmIServer) WhoAmI(ctx context.Context, _ *pb.WhoAmIRequest) (*pb.WhoAmIReply, error) {
	s.authorization = metadata.ValueFromIncomingContext(ctx, "authorization")
	return &pb.WhoAmIReply{Email: "kim@example.com", EmailVerified: true, Roles: []string{"writer"}}, s.err
}

func TestWhoAmI(t *testing.T) {
	require := require.New(t)
	handler := new(whoAmIServer)
	server := grpc.NewServer(grpc.UnaryInterceptor(abfsgrpc.ServerVersionMetadataInterceptor(pb.ABFS_ServiceDesc.ServiceName, "0.0.0", "1.0.0")))
	pb.RegisterABFSServer(server, handler)
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(err)
	go func() { _ = server.Serve(lis) }()
	t.Cleanup(server.Stop)
	// There is no login file, so this works only with the token that is passed.
	c := &loginCmd{ConfigProvider: &cmd.ConfigProvider{Config: &instance.Config{
		RemoteServers: []string{lis.Addr().String()},
		DisableTLS:    true,
		AuthType:      instance.AuthTypeOIDC,
		LoginFile:     filepath.Join(t.TempDir(), "login.json"),
	}}}

	who, err := c.whoAmI(context.Background(), "new-token")
	require.NoError(err)
	require.Equal([]string{"Bearer new-token"}, handler.authorization)
	require.Equal(&caller{Email: "kim@example.com", EmailVerified: true, Roles: []string{"writer"}}, who)

	handler.err = status.Error(codes.Unauthenticated, "invalid token")
	_, err = c.whoAmI(context.Background(), "new-token")
	require.Equal(codes.Unauthenticated, status.Code(err))
}

func TestLogout(t *testing.T) {
	require := require.New(t)
	config := &instance.Config{AuthType: instance.AuthTypeOIDC, LoginFile: filepath.Join(t.TempDir(), "login.json")}
	require.NoError(oidclogin.Save(context.Background(), config.LoginFile, &oidclogin.Login{Issuer: "https://login.example.com", IDToken: "token"}))
	require.NoError(logout(context.Background(), config))
	require.NoFileExists(config.LoginFile)
	require.NoError(logout(context.Background(), config))
}

func TestExchangeError_NoBody(t *testing.T) {
	err := &oauth2.RetrieveError{Response: &http.Response{Status: "502 Bad Gateway"}, Body: []byte("secret-code")}
	require.Equal(t, "502 Bad Gateway", exchangeError(err))
}

func TestParseAddress_WithoutScheme(t *testing.T) {
	answer, err := parseAddress("localhost:8917/?state=s&code=a%2Fb")
	require.NoError(t, err)
	require.Equal(t, url.Values{"state": {"s"}, "code": {"a/b"}}, answer)
}
