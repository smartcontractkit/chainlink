//go:debug netdns=go
package network

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smartcontractkit/chainlink-common/pkg/logger"
)

func TestHTTPClient_Send(t *testing.T) {
	if testing.Short() {
		t.Skip("too slow for testing.Short")
	}

	t.Parallel()

	// Setup the test environment
	lggr := logger.Test(t)
	// Define test cases
	tests := []struct {
		name             string
		setupServer      func() *httptest.Server
		configOption     func(*HTTPClientConfig)
		request          HTTPRequest
		giveMaxRespBytes uint32
		expectedError    error
		expectedResp     *HTTPResponse
	}{
		{
			name: "successful request",
			setupServer: func() *httptest.Server {
				return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.WriteHeader(http.StatusOK)
					_, err2 := w.Write([]byte("success"))
					assert.NoError(t, err2)
				}))
			},
			request: HTTPRequest{
				Method:  "GET",
				URL:     "/",
				Headers: map[string]string{},
				Body:    nil,
				Timeout: 2 * time.Second,
			},
			expectedError: nil,
			expectedResp: &HTTPResponse{
				StatusCode: http.StatusOK,
				Headers:    map[string]string{"Content-Length": "7"},
				Body:       []byte("success"),
			},
		},
		{
			name: "transmits headers",
			setupServer: func() *httptest.Server {
				return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					assert.Equal(t, "bar", r.Header.Get("foo"))
					w.WriteHeader(http.StatusOK)
					_, err2 := w.Write([]byte("success"))
					assert.NoError(t, err2)
				}))
			},
			request: HTTPRequest{
				Method: "GET",
				URL:    "/",
				Headers: map[string]string{
					"foo": "bar",
				},
				Body:    nil,
				Timeout: 2 * time.Second,
			},
			expectedError: nil,
			expectedResp: &HTTPResponse{
				StatusCode: http.StatusOK,
				Headers:    map[string]string{"Content-Length": "7"},
				Body:       []byte("success"),
			},
		},
		{
			name: "context canceled due to timeout passed in request",
			setupServer: func() *httptest.Server {
				return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					time.Sleep(10 * time.Second)
					w.WriteHeader(http.StatusOK)
					_, err2 := w.Write([]byte("success"))
					assert.NoError(t, err2)
				}))
			},
			request: HTTPRequest{
				Method:  "GET",
				URL:     "/",
				Headers: map[string]string{},
				Body:    nil,
				Timeout: 1 * time.Second,
			},
			expectedError: context.DeadlineExceeded,
			expectedResp:  nil,
		},
		{
			name: "context canceled due to default timeout",
			setupServer: func() *httptest.Server {
				return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					time.Sleep(10 * time.Second)
					w.WriteHeader(http.StatusOK)
					_, err2 := w.Write([]byte("success"))
					assert.NoError(t, err2)
				}))
			},
			request: HTTPRequest{
				Method:  "GET",
				URL:     "/",
				Headers: map[string]string{},
				Body:    nil,
			},
			expectedError: context.DeadlineExceeded,
		},
		{
			name: "success with long timeout passed in request",
			setupServer: func() *httptest.Server {
				return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					time.Sleep(1 * time.Second)
					w.WriteHeader(http.StatusOK)
					_, err2 := w.Write([]byte("success"))
					assert.NoError(t, err2)
				}))
			},
			request: HTTPRequest{
				Method:  "GET",
				URL:     "/",
				Headers: map[string]string{},
				Body:    nil,
				Timeout: 2 * time.Second,
			},
			expectedResp: &HTTPResponse{
				StatusCode: http.StatusOK,
				Headers:    map[string]string{"Content-Length": "7"},
				Body:       []byte("success"),
			},
		},
		{
			name: "fails with long timeout capped by default",
			setupServer: func() *httptest.Server {
				return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					time.Sleep(1 * time.Second)
					w.WriteHeader(http.StatusOK)
					_, err2 := w.Write([]byte("success"))
					assert.NoError(t, err2)
				}))
			},
			request: HTTPRequest{
				Method:  "GET",
				URL:     "/",
				Headers: map[string]string{},
				Body:    nil,
				Timeout: 5 * time.Second,
			},
			configOption: func(hc *HTTPClientConfig) {
				hc.maxRequestDuration = 100 * time.Millisecond
			},
			expectedError: context.DeadlineExceeded,
		},
		{
			name: "server error",
			setupServer: func() *httptest.Server {
				return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.WriteHeader(http.StatusInternalServerError)
					_, err2 := w.Write([]byte("error"))
					assert.NoError(t, err2)
				}))
			},
			request: HTTPRequest{
				Method:  "GET",
				URL:     "/",
				Headers: map[string]string{},
				Body:    nil,
				Timeout: 2 * time.Second,
			},
			expectedError: nil,
			expectedResp: &HTTPResponse{
				StatusCode: http.StatusInternalServerError,
				Headers:    map[string]string{"Content-Length": "5"},
				Body:       []byte("error"),
			},
		},
		{
			name: "response too long with non-default config",
			setupServer: func() *httptest.Server {
				return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.WriteHeader(http.StatusOK)
					_, err2 := w.Write(make([]byte, 2048))
					assert.NoError(t, err2)
				}))
			},
			giveMaxRespBytes: 1024,
			request: HTTPRequest{
				Method:  "GET",
				URL:     "/",
				Headers: map[string]string{},
				Body:    nil,
				Timeout: 2 * time.Second,
			},
			expectedError: &http.MaxBytesError{},
			expectedResp:  nil,
		},
		{
			name: "success with long response and default config",
			setupServer: func() *httptest.Server {
				return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.WriteHeader(http.StatusOK)
					_, err2 := w.Write(make([]byte, 2048))
					assert.NoError(t, err2)
				}))
			},
			request: HTTPRequest{
				Method:  "GET",
				URL:     "/",
				Headers: map[string]string{},
				Body:    nil,
				Timeout: 2 * time.Second,
			},
			expectedResp: &HTTPResponse{
				StatusCode: http.StatusOK,
				Headers:    map[string]string{"Content-Length": "2048"},
				Body:       make([]byte, 2048),
			},
		},
		{
			name: "redirects are blocked",
			setupServer: func() *httptest.Server {
				count := 0
				return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					count++
					if count <= 1 {
						http.Redirect(w, r, "/", http.StatusMovedPermanently)
					} else {
						w.WriteHeader(http.StatusOK)
					}
					count++
				}))
			},
			request: HTTPRequest{
				Method:  "GET",
				URL:     "/",
				Headers: map[string]string{},
				Body:    nil,
				Timeout: 2 * time.Second,
			},
			expectedError: errors.New("redirects are not allowed"),
		},
	}

	// Execute test cases
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := tt.setupServer()
			defer server.Close()

			u, err := url.Parse(server.URL)
			require.NoError(t, err)

			hostname, port := u.Hostname(), u.Port()
			portInt, err := strconv.ParseInt(port, 10, 32)
			require.NoError(t, err)

			config := &HTTPClientConfig{
				MaxResponseBytes: tt.giveMaxRespBytes,
				AllowedIPs:       []string{hostname},
				AllowedPorts:     []int{int(portInt)},
			}

			client, err := NewHTTPClient(*config, lggr)
			require.NoError(t, err)

			if tt.configOption != nil {
				hc, ok := client.(*httpClient)
				require.True(t, ok)
				tt.configOption(&hc.config)
			}

			tt.request.URL = server.URL + tt.request.URL

			resp, err := client.Send(t.Context(), tt.request)
			if tt.expectedError != nil {
				require.Error(t, err)
				require.ErrorContains(t, err, tt.expectedError.Error())
				return
			}

			require.NoError(t, err)
			require.Equal(t, tt.expectedResp.StatusCode, resp.StatusCode)
			for k, v := range tt.expectedResp.Headers {
				value, ok := resp.Headers[k]
				require.True(t, ok)
				require.Equal(t, v, value)
			}
			require.Equal(t, tt.expectedResp.Body, resp.Body)
		})
	}
}

// IMPORTANT: The behaviour of Go's network stack is heavily dependent on the platform;
// this means that the errors returned can change depending on whether the tests are
// run on osx or on linux.
func TestHTTPClient_BlocksUnallowed(t *testing.T) {
	if testing.Short() {
		t.Skip("too slow for testing.Short")
	}

	t.Parallel()

	// Setup the test environment
	lggr := logger.Test(t)
	// Define test cases
	tests := []struct {
		name          string
		url           string
		expectedError string
		blockPort     bool
	}{
		{
			name:          "blocked port",
			url:           "http://177.0.0.1:8080",
			expectedError: "port: 8080 not found in allowlist",
			blockPort:     true,
		},
		{
			name:          "blocked scheme",
			url:           "file://127.0.0.1",
			expectedError: "scheme: file not found in allowlist",
		},
		{
			name:          "explicitly blocked IP",
			url:           "http://169.254.0.1",
			expectedError: "ip: 169.254.0.1 not found in allowlist",
		},
		{
			name:          "explicitly blocked IP - internal network",
			url:           "http://169.254.0.1",
			expectedError: "ip: 169.254.0.1 not found in allowlist",
		},
		{
			name:          "explicitly blocked IP - loopback",
			url:           "http://127.0.0.1",
			expectedError: "ip: 127.0.0.1 not found in allowlist",
		},
		{
			name:          "explicitly blocked IP - loopback without scheme",
			url:           "127.0.0.1",
			expectedError: "host:  is not valid",
		},
		{
			name:          "explicitly blocked IP - loopback",
			url:           "https://⑫7.0.0.1",
			expectedError: "ip: 127.0.0.1 not found in allowlist",
		},
		{
			name:          "explicitly blocked IP - loopback shortened",
			url:           "https://127.1",
			expectedError: "no such host",
		},
		{
			name:          "explicitly blocked IP - loopback shortened",
			url:           "https://127.0.1",
			expectedError: "no such host",
		},
		{
			name:          "explicitly blocked IP - loopback hex encoded with separators",
			url:           `https://0x7F.0x00.0x00.0x01`,
			expectedError: "no such host",
		},
		{
			name:          "explicitly blocked IP - loopback octal encoded",
			url:           `https://0177.0000.0000.0001`,
			expectedError: "no such host",
		},
		{
			name:          "explicitly blocked IP - loopback binary encoded",
			url:           `https://01111111.00000000.00000000.00000001`,
			expectedError: "no such host",
		},
		{
			name:          "explicitly blocked IP - loopback - dword no escape",
			url:           "https://2130706433",
			expectedError: "no such host",
		},
		{
			name:          "explicitly blocked IP - loopback - dword with overflow no escape",
			url:           "https://45080379393",
			expectedError: "no such host",
		},
		{
			name:          "explicitly blocked IP - loopback - ipv6",
			url:           `https://[::1]`,
			expectedError: expErrIPV6Blocked,
		},
		{
			name:          "explicitly blocked IP - loopback ipv6 mapped ipv4",
			url:           `https://[::FFF:7F00:0001]`,
			expectedError: expErrIPV6Blocked,
		},
		{
			name:          "explicitly blocked IP - loopback long-form",
			url:           `https://[0000:0000:0000:0000:0000:0000:0000:0001]`,
			expectedError: expErrIPV6Blocked,
		},
		{
			name:          "explicitly blocked IP - current network",
			url:           "http://0.0.0.0/endpoint",
			expectedError: "ip: 0.0.0.0 not found in allowlist",
		},
		{
			name:          "explicitly blocked IP - current network - octal",
			url:           "http://0000.0000.0000.0001",
			expectedError: "no such host",
		},
		{
			name:          "explicitly blocked IP - current network - hex",
			url:           "http://0x00.0x00.0x00.0x01",
			expectedError: "no such host",
		},
		{
			name:          "explicitly blocked IP - current network - binary",
			url:           "http://00000000.00000000.00000000.00000001",
			expectedError: "no such host",
		},
		{
			name:          "explicitly blocked IP - current network - shortened",
			url:           "http://1",
			expectedError: "no such host",
		},
		{
			name:          "explicitly blocked IP - current network - shortened",
			url:           "http://0.1",
			expectedError: "no such host",
		},
		{
			name:          "explicitly blocked IP - current network - shortened",
			url:           "http://0.0.1",
			expectedError: "no such host",
		},
		{
			name:          "explicitly blocked IP - dword",
			url:           "http://42949672961",
			expectedError: "no such host",
		},
		{
			name:          "explicitly blocked IP - ipv6 mapped",
			url:           "http://[::FFFF:0000:0001]",
			expectedError: expErrNotAllowed,
		},
		{
			name:          "explicitly blocked IP - ipv6 mapped",
			url:           "http://[::FFFF:0.0.0.1]",
			expectedError: expErrNotAllowed,
		},
		{
			name:          "explicitly blocked IP - loopback ipv6 mapped ipv4",
			url:           `https://[::FFFF:127.0.0.1]`,
			expectedError: expErrNotAllowed,
		},
	}

	// Execute test cases
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			testURL, err := url.Parse(tt.url)
			require.NoError(t, err)

			if testURL.Port() == "" {
				// Setup a test server so the request succeeds if we don't block it, then modify the URL to add the port to it.
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.WriteHeader(http.StatusOK)
				}))
				defer server.Close()

				u, ierr := url.Parse(server.URL)
				require.NoError(t, ierr)

				testURL.Host = testURL.Hostname() + ":" + u.Port()
			}

			portInt, err := strconv.ParseInt(testURL.Port(), 10, 64)
			require.NoError(t, err)

			allowedPorts := []int{}
			if !tt.blockPort {
				allowedPorts = []int{int(portInt)}
			}

			config := HTTPClientConfig{
				MaxResponseBytes: 1024,
				DefaultTimeout:   5 * time.Second,
				AllowedPorts:     allowedPorts,
			}

			client, err := NewHTTPClient(config, lggr)
			require.NoError(t, err)

			_, err = client.Send(t.Context(), HTTPRequest{
				Method:  "GET",
				URL:     testURL.String(),
				Headers: map[string]string{},
				Body:    nil,
				Timeout: 10 * time.Second,
			})
			require.Error(t, err)
			require.ErrorContains(t, err, tt.expectedError)
		})
	}
}

func TestHTTPClient_AllowedIPsCIDR(t *testing.T) {
	t.Parallel()

	// Setup the test environment
	lggr := logger.Test(t)

	// Start a test server
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	u, err := url.Parse(server.URL)
	require.NoError(t, err)

	hostname, port := u.Hostname(), u.Port()
	t.Logf("hostname: %s, port: %s", hostname, port)
	portInt, err := strconv.ParseInt(port, 10, 32)
	require.NoError(t, err)

	// Define test cases
	tests := []struct {
		name          string
		allowedCIDRs  []string
		expectedError string
	}{
		{
			name:          "allowed CIDR block",
			allowedCIDRs:  []string{"127.0.0.1/32"},
			expectedError: "",
		},
		{
			name:          "blocked CIDR block",
			allowedCIDRs:  []string{"192.168.1.0/24"},
			expectedError: "ip: 127.0.0.1 not found in allowlist",
		},
	}

	// Execute test cases
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			config := HTTPClientConfig{
				MaxResponseBytes: 1024,
				DefaultTimeout:   5 * time.Second,
				AllowedPorts:     []int{int(portInt)},
				AllowedIPsCIDR:   tt.allowedCIDRs,
			}

			client, err := NewHTTPClient(config, lggr)
			require.NoError(t, err)

			_, err = client.Send(t.Context(), HTTPRequest{
				Method:  "GET",
				URL:     server.URL,
				Headers: map[string]string{},
				Body:    nil,
				Timeout: 1 * time.Second,
			})

			if tt.expectedError != "" {
				require.Error(t, err)
				require.ErrorContains(t, err, tt.expectedError)
				require.ErrorIs(t, err, ErrBlockedRequest, "blocked CIDR requests should be wrapped with ErrBlockedRequest")
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func Test_ConfigApplyDefaults(t *testing.T) {
	t.Parallel()
	t.Run("successfully overrides defaults", func(t *testing.T) {
		config := HTTPClientConfig{
			MaxResponseBytes:       1024,
			MaxResponseHeaderBytes: 2048,
			DefaultTimeout:         5 * time.Second,
		}
		config.ApplyDefaults()
		require.Equal(t, uint32(1024), config.MaxResponseBytes)
		require.Equal(t, uint32(2048), config.MaxResponseHeaderBytes)
		require.Equal(t, 5*time.Second, config.DefaultTimeout)
	})

	t.Run("successfully sets default values", func(t *testing.T) {
		config := HTTPClientConfig{}
		config.ApplyDefaults()
		require.Equal(t, defaultMaxResponseBytes, config.MaxResponseBytes) // 30MB
		require.Equal(t, defaultMaxResponseHeaderBytes, config.MaxResponseHeaderBytes)
		require.Equal(t, defaultTimeout, config.DefaultTimeout)
		require.Equal(t, defaultAllowedPorts, config.AllowedPorts)
		require.Equal(t, defaultAllowedSchemes, config.AllowedSchemes)
		require.Equal(t, defaultAllowedMethods, config.AllowedMethods)
		require.Equal(t, defaultBlockedHeaders, config.BlockedHeaders)
	})
}

func TestNewHTTPClient_PortRanges(t *testing.T) {
	t.Parallel()
	lggr := logger.Test(t)

	t.Run("expands port ranges into AllowedPorts", func(t *testing.T) {
		c, err := NewHTTPClient(HTTPClientConfig{
			AllowedPortRanges: []string{"8000-8003"},
		}, lggr)
		require.NoError(t, err)
		require.Equal(t, []int{8000, 8001, 8002, 8003}, c.(*httpClient).config.AllowedPorts)
	})

	t.Run("merges port ranges with explicit AllowedPorts", func(t *testing.T) {
		c, err := NewHTTPClient(HTTPClientConfig{
			AllowedPorts:      []int{443},
			AllowedPortRanges: []string{"8080-8082"},
		}, lggr)
		require.NoError(t, err)
		require.Equal(t, []int{443, 8080, 8081, 8082}, c.(*httpClient).config.AllowedPorts)
	})

	t.Run("multiple port ranges", func(t *testing.T) {
		c, err := NewHTTPClient(HTTPClientConfig{
			AllowedPortRanges: []string{"80-80", "443-443", "8000-8002"},
		}, lggr)
		require.NoError(t, err)
		require.Equal(t, []int{80, 443, 8000, 8001, 8002}, c.(*httpClient).config.AllowedPorts)
	})

	t.Run("port range suppresses default ports", func(t *testing.T) {
		c, err := NewHTTPClient(HTTPClientConfig{
			AllowedPortRanges: []string{"9000-9001"},
		}, lggr)
		require.NoError(t, err)
		require.Equal(t, []int{9000, 9001}, c.(*httpClient).config.AllowedPorts)
	})

	t.Run("single port treated as range of one", func(t *testing.T) {
		c, err := NewHTTPClient(HTTPClientConfig{
			AllowedPortRanges: []string{"8080"},
		}, lggr)
		require.NoError(t, err)
		require.Equal(t, []int{8080}, c.(*httpClient).config.AllowedPorts)
	})

	t.Run("rejects invalid port range format", func(t *testing.T) {
		_, err := NewHTTPClient(HTTPClientConfig{
			AllowedPortRanges: []string{"not-a-range"},
		}, lggr)
		require.ErrorContains(t, err, "invalid port range")
	})

	t.Run("rejects reversed port range", func(t *testing.T) {
		_, err := NewHTTPClient(HTTPClientConfig{
			AllowedPortRanges: []string{"9000-8000"},
		}, lggr)
		require.ErrorContains(t, err, "invalid port range")
	})

	t.Run("rejects port 0", func(t *testing.T) {
		_, err := NewHTTPClient(HTTPClientConfig{
			AllowedPortRanges: []string{"0-100"},
		}, lggr)
		require.ErrorContains(t, err, "start port must be >= 1")
	})

	t.Run("rejects port above 65535", func(t *testing.T) {
		_, err := NewHTTPClient(HTTPClientConfig{
			AllowedPortRanges: []string{"80-70000"},
		}, lggr)
		require.ErrorContains(t, err, "invalid port range")
	})
}

func TestHTTPClient_ValidateMethod(t *testing.T) {
	t.Parallel()
	lggr := logger.Test(t)

	tests := []struct {
		name           string
		allowedMethods []string
		requestMethod  string
		expectedError  string
	}{
		{
			name:           "allowed method - GET",
			allowedMethods: []string{"GET", "POST"},
			requestMethod:  "GET",
			expectedError:  "",
		},
		{
			name:           "allowed method case insensitive",
			allowedMethods: []string{"GET", "POST"},
			requestMethod:  "get",
			expectedError:  "",
		},
		{
			name:           "blocked method - TRACE",
			allowedMethods: []string{"GET", "POST"},
			requestMethod:  "TRACE",
			expectedError:  "HTTP method not allowed",
		},
		{
			name:           "default methods allow common but not TRACE",
			allowedMethods: []string{}, // Will use defaults
			requestMethod:  "TRACE",
			expectedError:  "HTTP method not allowed", // TRACE not in defaults
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			config := HTTPClientConfig{
				AllowedMethods: tt.allowedMethods,
				AllowedIPs:     []string{"127.0.0.1"},
				AllowedPorts:   []int{80, 443},
			}

			client, err := NewHTTPClient(config, lggr)
			require.NoError(t, err)

			httpClient := client.(*httpClient)
			err = httpClient.validateMethod(tt.requestMethod)

			if tt.expectedError != "" {
				require.Error(t, err)
				require.Contains(t, err.Error(), tt.expectedError)
				require.ErrorIs(t, err, ErrBlockedRequest, "blocked method errors should be ErrBlockedRequest")
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestHTTPClient_ValidateHeaders(t *testing.T) {
	t.Parallel()
	lggr := logger.Test(t)

	tests := []struct {
		name           string
		blockedHeaders []string
		requestHeaders map[string]string
		expectedError  string
	}{
		{
			name:           "safe headers allowed",
			blockedHeaders: []string{"keep-alive"},
			requestHeaders: map[string]string{
				"Content-Type": "application/json",
				"User-Agent":   "test-client",
			},
			expectedError: "",
		},
		{
			name:           "blocked header - host",
			blockedHeaders: []string{"host", "keep-alive"},
			requestHeaders: map[string]string{
				"Host":         "evil.com",
				"Content-Type": "application/json",
			},
			expectedError: "HTTP header not allowed",
		},
		{
			name:           "blocked header case insensitive",
			blockedHeaders: []string{"HOST", "KEEP_ALIVE"},
			requestHeaders: map[string]string{
				"host":         "evil.com",
				"Content-Type": "application/json",
			},
			expectedError: "HTTP header not allowed",
		},
		{
			name:           "blocked header - content-length",
			blockedHeaders: []string{"content-length"},
			requestHeaders: map[string]string{
				"Content-Length": "1000000",
				"Content-Type":   "application/json",
			},
			expectedError: "HTTP header not allowed",
		},
		{
			name:           "defaults block host header",
			blockedHeaders: []string{},
			requestHeaders: map[string]string{
				"Host":         "evil.com",
				"Content-Type": "application/json",
			},
			expectedError: "HTTP header not allowed",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			config := HTTPClientConfig{
				BlockedHeaders: tt.blockedHeaders,
				AllowedIPs:     []string{"127.0.0.1"},
				AllowedPorts:   []int{80, 443},
			}

			client, err := NewHTTPClient(config, lggr)
			require.NoError(t, err)

			httpClient := client.(*httpClient)
			err = httpClient.validateHeaders(tt.requestHeaders)

			if tt.expectedError != "" {
				require.Error(t, err)
				require.Contains(t, err.Error(), tt.expectedError)
				require.ErrorIs(t, err, ErrBlockedRequest, "blocked header errors should be ErrBlockedRequest")
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestHTTPClient_BlockedRequests_ReturnErrBlockedRequest(t *testing.T) {
	t.Parallel()

	lggr := logger.Test(t)

	tests := []struct {
		name           string
		url            string
		expectedError  string
		requestMethod  string
		requestHeaders map[string]string
	}{
		{
			name:          "blocked port",
			url:           "http://127.0.0.1:9999",
			expectedError: "port: 9999 not found in allowlist",
		},
		{
			name:          "blocked scheme",
			url:           "file:///etc/passwd",
			expectedError: "scheme: file not found in allowlist",
		},
		{
			name:          "blocked IP",
			url:           "http://169.254.0.1:80",
			expectedError: "ip: 169.254.0.1 not found in allowlist",
		},
		{
			name:          "blocked IPv6",
			url:           "http://[::1]:80",
			expectedError: "ipv6 blocked",
		},
		{
			name:          "blocked method",
			url:           "http://127.0.0.1:80",
			expectedError: "HTTP method not allowed",
			requestMethod: "TRACE",
		},
		{
			name:          "blocked header",
			url:           "http://127.0.0.1:80",
			expectedError: "HTTP header not allowed",
			requestHeaders: map[string]string{
				"Host": "evil.com", // Host is blocked by default
			},
		},
	}

	// Execute test cases
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Use default config - this will apply all the default security restrictions
			config := HTTPClientConfig{}
			client, err := NewHTTPClient(config, lggr)
			require.NoError(t, err)

			method := tt.requestMethod
			if method == "" {
				method = "GET"
			}

			headers := tt.requestHeaders
			if headers == nil {
				headers = map[string]string{}
			}

			_, err = client.Send(t.Context(), HTTPRequest{
				Method:  method,
				URL:     tt.url,
				Headers: headers,
				Body:    nil,
				Timeout: 1 * time.Second,
			})

			require.Error(t, err)
			require.ErrorIs(t, err, ErrBlockedRequest, "blocked requests should return ErrBlockedRequest")
			require.ErrorContains(t, err, tt.expectedError)
		})
	}
}

func TestHTTPClient_RedirectIsErrBlockedRequest(t *testing.T) {
	t.Parallel()

	lggr := logger.Test(t)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/redirected", http.StatusMovedPermanently)
	}))
	defer server.Close()

	u, err := url.Parse(server.URL)
	require.NoError(t, err)

	hostname, port := u.Hostname(), u.Port()
	portInt, err := strconv.ParseInt(port, 10, 32)
	require.NoError(t, err)

	config := HTTPClientConfig{
		AllowedIPs:   []string{hostname},
		AllowedPorts: []int{int(portInt)},
	}

	client, err := NewHTTPClient(config, lggr)
	require.NoError(t, err)

	_, err = client.Send(t.Context(), HTTPRequest{
		Method:  "GET",
		URL:     server.URL + "/",
		Headers: map[string]string{},
		Body:    nil,
		Timeout: 2 * time.Second,
	})

	require.Error(t, err)
	require.ErrorIs(t, err, ErrBlockedRequest, "redirect responses should be flagged as ErrBlockedRequest")
	require.ErrorContains(t, err, "redirects are not allowed")
}

func TestTruncateLogError(t *testing.T) {
	t.Parallel()

	lggr := logger.Test(t)

	// Start a server only to obtain an allowlisted host/port, then close it so
	// requests fail at the transport layer with a *url.Error.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	target := server.URL + "/my/path?token=abc123"
	server.Close()

	u, err := url.Parse(server.URL)
	require.NoError(t, err)
	portInt, err := strconv.ParseInt(u.Port(), 10, 32)
	require.NoError(t, err)

	config := HTTPClientConfig{
		AllowedIPs:   []string{u.Hostname()},
		AllowedPorts: []int{int(portInt)},
	}

	client, err := NewHTTPClient(config, lggr)
	require.NoError(t, err)

	// Grab the underlying doer so we get the raw *url.Error; Send wraps it.
	hc, ok := client.(*httpClient)
	require.True(t, ok, "NewHTTPClient should return a *httpClient")

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, target, nil)
	require.NoError(t, err)

	resp, doErr := hc.client.Do(req)
	require.Error(t, doErr)
	if resp != nil {
		resp.Body.Close()
	}

	var urlErr *url.Error
	require.ErrorAs(t, doErr, &urlErr, "http doer failures should be *url.Error")
	require.ErrorContains(t, urlErr, "my/path")
	require.ErrorContains(t, urlErr, "token=abc123")

	sanitized := truncateLogError(doErr)
	require.Error(t, sanitized)

	// Scheme and host are preserved...
	require.Contains(t, sanitized.Error(), u.Scheme+"://"+u.Host)
	// ...while the path and query are stripped.
	require.NotContains(t, sanitized.Error(), "my/path")
	require.NotContains(t, sanitized.Error(), "token=abc123")
	// The underlying cause is preserved for errors.Is/As checks.
	require.ErrorIs(t, sanitized, urlErr.Err)
}

// verifyBackwardCompatibility checks that all keys in MultiHeaders are also present in Headers
// with non-empty values.
func verifyBackwardCompatibility(t *testing.T, headers map[string]string, multiHeaders map[string][]string) {
	for key := range maps.Keys(multiHeaders) {
		require.NotEmpty(t, headers[key], "Headers should contain %s for backward compatibility", key)
	}
}

func TestHTTPClient_MultiHeaders(t *testing.T) {
	t.Parallel()

	lggr := logger.Test(t)

	t.Run("response with multiple Set-Cookie headers", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// Set multiple Set-Cookie headers (cannot be comma-separated per RFC 6265)
			w.Header().Add("Set-Cookie", "sessionid=abc123; Path=/; HttpOnly")
			w.Header().Add("Set-Cookie", "csrf_token=xyz789; Path=/; Secure")
			w.Header().Add("Set-Cookie", "pref=dark; Path=/")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("success"))
		}))
		defer server.Close()

		u, err := url.Parse(server.URL)
		require.NoError(t, err)
		hostname, port := u.Hostname(), u.Port()
		portInt, err := strconv.ParseInt(port, 10, 32)
		require.NoError(t, err)

		config := &HTTPClientConfig{
			MaxResponseBytes: 1024,
			AllowedIPs:       []string{hostname},
			AllowedPorts:     []int{int(portInt)},
		}

		client, err := NewHTTPClient(*config, lggr)
		require.NoError(t, err)

		resp, err := client.Send(t.Context(), HTTPRequest{
			Method:  "GET",
			URL:     server.URL,
			Headers: map[string]string{},
			Body:    nil,
			Timeout: 2 * time.Second,
		})

		require.NoError(t, err)
		require.Equal(t, http.StatusOK, resp.StatusCode)

		// Verify MultiHeaders contains all Set-Cookie values
		require.NotNil(t, resp.MultiHeaders, "MultiHeaders should not be nil")
		setCookieValues, ok := resp.MultiHeaders["Set-Cookie"]
		require.True(t, ok, "Set-Cookie header should be in MultiHeaders")
		require.Len(t, setCookieValues, 3, "Should have 3 Set-Cookie headers")
		require.Contains(t, setCookieValues, "sessionid=abc123; Path=/; HttpOnly")
		require.Contains(t, setCookieValues, "csrf_token=xyz789; Path=/; Secure")
		require.Contains(t, setCookieValues, "pref=dark; Path=/")

		// Verify Headers field has comma-joined values for backward compatibility
		require.NotEmpty(t, resp.Headers["Set-Cookie"], "Headers should contain Set-Cookie")
		require.Contains(t, resp.Headers["Set-Cookie"], "sessionid=abc123")
		require.Contains(t, resp.Headers["Set-Cookie"], "csrf_token=xyz789")
		require.Contains(t, resp.Headers["Set-Cookie"], "pref=dark")

		// Verify backward compatibility: all keys in MultiHeaders should be in Headers
		verifyBackwardCompatibility(t, resp.Headers, resp.MultiHeaders)
	})

	t.Run("response with multiple Via headers", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// Set multiple Via headers (can be comma-separated, but we preserve all values)
			w.Header().Add("Via", "1.0 proxy1")
			w.Header().Add("Via", "1.1 proxy2")
			w.Header().Add("Via", "1.1 proxy3")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("success"))
		}))
		defer server.Close()

		u, err := url.Parse(server.URL)
		require.NoError(t, err)
		hostname, port := u.Hostname(), u.Port()
		portInt, err := strconv.ParseInt(port, 10, 32)
		require.NoError(t, err)

		config := &HTTPClientConfig{
			MaxResponseBytes: 1024,
			AllowedIPs:       []string{hostname},
			AllowedPorts:     []int{int(portInt)},
		}

		client, err := NewHTTPClient(*config, lggr)
		require.NoError(t, err)

		resp, err := client.Send(t.Context(), HTTPRequest{
			Method:  "GET",
			URL:     server.URL,
			Headers: map[string]string{},
			Body:    nil,
			Timeout: 2 * time.Second,
		})

		require.NoError(t, err)
		require.Equal(t, http.StatusOK, resp.StatusCode)

		// Verify MultiHeaders contains all Via values
		require.NotNil(t, resp.MultiHeaders)
		viaValues, ok := resp.MultiHeaders["Via"]
		require.True(t, ok, "Via header should be in MultiHeaders")
		require.Len(t, viaValues, 3, "Should have 3 Via headers")
		require.Contains(t, viaValues, "1.0 proxy1")
		require.Contains(t, viaValues, "1.1 proxy2")
		require.Contains(t, viaValues, "1.1 proxy3")

		// Verify Headers field has comma-joined values
		require.Equal(t, "1.0 proxy1,1.1 proxy2,1.1 proxy3", resp.Headers["Via"])

		// Verify backward compatibility: all keys in MultiHeaders should be in Headers
		verifyBackwardCompatibility(t, resp.Headers, resp.MultiHeaders)
	})

	t.Run("response with single header value", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("success"))
		}))
		defer server.Close()

		u, err := url.Parse(server.URL)
		require.NoError(t, err)
		hostname, port := u.Hostname(), u.Port()
		portInt, err := strconv.ParseInt(port, 10, 32)
		require.NoError(t, err)

		config := &HTTPClientConfig{
			MaxResponseBytes: 1024,
			AllowedIPs:       []string{hostname},
			AllowedPorts:     []int{int(portInt)},
		}

		client, err := NewHTTPClient(*config, lggr)
		require.NoError(t, err)

		resp, err := client.Send(t.Context(), HTTPRequest{
			Method:  "GET",
			URL:     server.URL,
			Headers: map[string]string{},
			Body:    nil,
			Timeout: 2 * time.Second,
		})

		require.NoError(t, err)
		require.Equal(t, http.StatusOK, resp.StatusCode)

		// Verify MultiHeaders contains single value
		require.NotNil(t, resp.MultiHeaders)
		contentTypeValues, ok := resp.MultiHeaders["Content-Type"]
		require.True(t, ok, "Content-Type header should be in MultiHeaders")
		require.Len(t, contentTypeValues, 1, "Should have 1 Content-Type header")
		require.Equal(t, "application/json", contentTypeValues[0])

		// Verify Headers field matches
		require.Equal(t, "application/json", resp.Headers["Content-Type"])

		// Verify backward compatibility: all keys in MultiHeaders should be in Headers
		verifyBackwardCompatibility(t, resp.Headers, resp.MultiHeaders)
	})

	t.Run("response with no headers", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusNoContent)
		}))
		defer server.Close()

		u, err := url.Parse(server.URL)
		require.NoError(t, err)
		hostname, port := u.Hostname(), u.Port()
		portInt, err := strconv.ParseInt(port, 10, 32)
		require.NoError(t, err)

		config := &HTTPClientConfig{
			MaxResponseBytes: 1024,
			AllowedIPs:       []string{hostname},
			AllowedPorts:     []int{int(portInt)},
		}

		client, err := NewHTTPClient(*config, lggr)
		require.NoError(t, err)

		resp, err := client.Send(t.Context(), HTTPRequest{
			Method:  "GET",
			URL:     server.URL,
			Headers: map[string]string{},
			Body:    nil,
			Timeout: 2 * time.Second,
		})

		require.NoError(t, err)
		require.Equal(t, http.StatusNoContent, resp.StatusCode)

		// MultiHeaders should not be nil
		require.NotNil(t, resp.MultiHeaders, "MultiHeaders should not be nil even if empty")
		// If there are headers (like Date), they should be in MultiHeaders
		if len(resp.MultiHeaders) > 0 {
			// Verify that any headers present have at least one value
			for key, values := range resp.MultiHeaders {
				require.NotEmpty(t, values, "Header %s should have at least one value", key)
			}
			// Verify backward compatibility: all keys in MultiHeaders should be in Headers
			verifyBackwardCompatibility(t, resp.Headers, resp.MultiHeaders)
		}
		require.NotNil(t, resp.Headers, "Headers should not be nil even if empty")
	})
}

func TestHTTPClientConfig_MergeMaxResponseHeaderBytes(t *testing.T) {
	t.Parallel()
	base := HTTPClientConfig{MaxResponseHeaderBytes: 1000}
	require.Equal(t, uint32(1000), base.merge(HTTPClientConfig{}).MaxResponseHeaderBytes, "unset override keeps the base")
	require.Equal(t, uint32(500), base.merge(HTTPClientConfig{MaxResponseHeaderBytes: 500}).MaxResponseHeaderBytes)
}

// Response headers are read before, and separately from, the body limit, so they need their own
// cap. Without one, net/http accepts up to 10 MiB of headers per response.
func TestHTTPClient_MaxResponseHeaderBytes(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		limit       uint32 // 0 uses the default
		headerBytes int
		wantErr     bool
	}{
		{name: "headers under the limit", limit: 4096, headerBytes: 1000},
		{name: "headers over the limit", limit: 4096, headerBytes: 8000, wantErr: true},
		{name: "default limit allows ordinary headers", headerBytes: 16_000},
		{name: "default limit is below net/http's 10 MiB", headerBytes: 2 * int(defaultMaxResponseHeaderBytes), wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("X-Large", strings.Repeat("a", tc.headerBytes))
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte("ok"))
			}))
			defer server.Close()

			u, err := url.Parse(server.URL)
			require.NoError(t, err)
			port, err := strconv.Atoi(u.Port())
			require.NoError(t, err)

			client, err := NewHTTPClient(HTTPClientConfig{
				MaxResponseBytes:       1024,
				MaxResponseHeaderBytes: tc.limit,
				AllowedIPs:             []string{u.Hostname()},
				AllowedPorts:           []int{port},
			}, logger.Test(t))
			require.NoError(t, err)

			resp, err := client.Send(t.Context(), HTTPRequest{Method: "GET", URL: server.URL, Timeout: 5 * time.Second})
			if tc.wantErr {
				require.ErrorIs(t, err, ErrHTTPSend)
				require.ErrorContains(t, err, "headers exceeded")
				return
			}
			require.NoError(t, err)
			require.Equal(t, http.StatusOK, resp.StatusCode)
			require.Len(t, resp.MultiHeaders["X-Large"][0], tc.headerBytes)
		})
	}
}
