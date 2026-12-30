package trace

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

var testS3Config = S3Config{
	BucketName: "bucket",
	Region:     "us-east-1",
	AccessKey:  "access",
	SecretKey:  "secret",
}

// startS3Server points the AWS SDK at a local HTTP server for one test.
func startS3Server(t *testing.T, handler http.HandlerFunc) {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	t.Setenv("AWS_ENDPOINT_URL_S3", srv.URL)
	// Ignore the AWS configuration of the machine that runs the test.
	t.Setenv("AWS_CONFIG_FILE", filepath.Join(t.TempDir(), "none"))
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", filepath.Join(t.TempDir(), "none"))
	t.Setenv("AWS_PROFILE", "")
	t.Setenv("AWS_CA_BUNDLE", "")
}

// requireSigned fails the test if the request is not signed with testS3Config.
func requireSigned(t *testing.T, r *http.Request) {
	t.Helper()
	auth := r.Header.Get("Authorization")
	if !strings.HasPrefix(auth, "AWS4-HMAC-SHA256 Credential=access/") ||
		!strings.Contains(auth, "/us-east-1/s3/aws4_request") {
		t.Errorf("unexpected Authorization header %q", auth)
	}
}

func TestPushS3(t *testing.T) {
	const content = "{\"msg\":1}\n{\"msg\":2}\n"
	file := filepath.Join(t.TempDir(), "table.jsonl")
	require.NoError(t, os.WriteFile(file, []byte(content), 0o600))

	push := func(t *testing.T) error {
		t.Helper()
		f, err := os.Open(file)
		require.NoError(t, err)
		defer f.Close()
		return PushS3("chain", "node", testS3Config, f)
	}

	t.Run("uploads the file", func(t *testing.T) {
		var method, path, body string
		startS3Server(t, func(_ http.ResponseWriter, r *http.Request) {
			requireSigned(t, r)
			bz, err := io.ReadAll(r.Body)
			if err != nil {
				t.Error(err)
			}
			method, path, body = r.Method, r.URL.Path, string(bz)
		})
		require.NoError(t, push(t))
		require.Equal(t, http.MethodPut, method)
		require.Equal(t, "/bucket/chain/node/table.jsonl", path)
		require.Equal(t, content, body)
	})

	t.Run("returns the error of the server", func(t *testing.T) {
		startS3Server(t, func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprint(w, "<Error><Code>AccessDenied</Code></Error>")
		})
		require.ErrorContains(t, push(t), "AccessDenied")
	})
}

// TestS3Download checks that the download reads all pages of the list and
// writes only the requested tables.
func TestS3Download(t *testing.T) {
	const prefix = "chain/"
	startS3Server(t, func(w http.ResponseWriter, r *http.Request) {
		requireSigned(t, r)
		query := r.URL.Query()
		if !query.Has("list-type") {
			fmt.Fprint(w, "content of "+r.URL.Path)
			return
		}
		if r.URL.Path != "/bucket" && r.URL.Path != "/bucket/" || query.Get("prefix") != prefix {
			t.Errorf("unexpected list request %s", r.URL)
		}
		if query.Get("continuation-token") == "" {
			fmt.Fprint(w, "<ListBucketResult><IsTruncated>true</IsTruncated><NextContinuationToken>next</NextContinuationToken>"+
				"<Contents><Key>chain/node-0/a.jsonl</Key></Contents><Contents><Key>chain/node-0/b.jsonl</Key></Contents></ListBucketResult>")
			return
		}
		fmt.Fprint(w, "<ListBucketResult><IsTruncated>false</IsTruncated><Contents><Key>chain/node-1/a.jsonl</Key></Contents></ListBucketResult>")
	})

	dst := t.TempDir()
	require.NoError(t, S3Download(dst, prefix, testS3Config, "a"))
	for _, key := range []string{"chain/node-0/a.jsonl", "chain/node-1/a.jsonl"} {
		got, err := os.ReadFile(filepath.Join(dst, key))
		require.NoError(t, err)
		require.Equal(t, "content of /bucket/"+key, string(got))
	}
	require.NoFileExists(t, filepath.Join(dst, "chain/node-0/b.jsonl"))
}
