package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestMain(m *testing.M) {
	slog.SetDefault(newJsonLogger(os.Stderr))
	os.Exit(m.Run())
}

func setBitbucketConfig(t *testing.T) {
	t.Helper()
	setTargetConfigs(t, defaultTargetConfig())
}

func defaultTargetConfig() artifactoryTargetConfig {
	return artifactoryTargetConfig{
		Url:                     "https://artifactory.example.com",
		BitbucketBaseUrl:        "https://bitbucket.example.com",
		BitbucketGroupKey:       "team",
		BitbucketProjectKey:     "PROJ",
		BitbucketRepositorySlug: "repo-config",
	}
}

func setTargetConfigs(t *testing.T, targets ...artifactoryTargetConfig) {
	t.Helper()
	configuredTargets, err := json.Marshal(targets)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("ARTIFACTORY_TARGETS", string(configuredTargets))
}

func TestBitbucketConfiguration(t *testing.T) {
	setBitbucketConfig(t)

	clients, err := newArtifactoryClients()
	if err != nil {
		t.Fatal(err)
	}
	if got, want := clients[0].bitbucketBaseUrl, "https://bitbucket.example.com"; got != want {
		t.Errorf("Bitbucket base url = %q, want %q", got, want)
	}
	if got, want := clients[0].bitbucketGroupKey, "team"; got != want {
		t.Errorf("Bitbucket group key = %q, want %q", got, want)
	}

	t.Run("requires base url", func(t *testing.T) {
		target := defaultTargetConfig()
		target.BitbucketBaseUrl = " "
		setTargetConfigs(t, target)
		if _, err := newArtifactoryClients(); err == nil {
			t.Fatal("newArtifactoryClients() succeeded without Bitbucket base url")
		}
	})
	t.Run("requires grouping key", func(t *testing.T) {
		target := defaultTargetConfig()
		target.BitbucketGroupKey = " "
		setTargetConfigs(t, target)
		if _, err := newArtifactoryClients(); err == nil {
			t.Fatal("newArtifactoryClients() succeeded without Bitbucket grouping key")
		}
	})
	t.Run("requires project key and repository slug", func(t *testing.T) {
		target := defaultTargetConfig()
		target.BitbucketProjectKey = ""
		setTargetConfigs(t, target)
		if _, err := newArtifactoryClients(); err == nil {
			t.Fatal("newArtifactoryClients() succeeded without Bitbucket project key")
		}
		target = defaultTargetConfig()
		target.BitbucketRepositorySlug = ""
		setTargetConfigs(t, target)
		if _, err := newArtifactoryClients(); err == nil {
			t.Fatal("newArtifactoryClients() succeeded without Bitbucket repository slug")
		}
	})
}

func TestTargetPasswordEnvironmentVariables(t *testing.T) {
	setBitbucketConfig(t)
	target := defaultTargetConfig()
	target.Username = "artifactory-user"
	target.PasswordEnv = "ARTIFACTORY_PASSWORD_SECRET"
	target.BitbucketUsername = "bitbucket-user"
	target.BitbucketPasswordEnv = "BITBUCKET_PASSWORD_SECRET"
	setTargetConfigs(t, target)
	t.Setenv("ARTIFACTORY_PASSWORD_SECRET", "artifactory-password")
	t.Setenv("BITBUCKET_PASSWORD_SECRET", "bitbucket-password")

	clients, err := newArtifactoryClients()
	if err != nil {
		t.Fatal(err)
	}
	if got, want := clients[0].password, "artifactory-password"; got != want {
		t.Errorf("Artifactory password = %q, want resolved secret value", got)
	}
	if got, want := clients[0].bitbucketPassword, "bitbucket-password"; got != want {
		t.Errorf("Bitbucket password = %q, want resolved secret value", got)
	}
}

func TestTargetPasswordEnvironmentVariableValidation(t *testing.T) {
	tests := []struct {
		name  string
		setup func(*artifactoryTargetConfig)
		env   string
		value string
	}{
		{
			name: "missing Artifactory password secret",
			setup: func(target *artifactoryTargetConfig) {
				target.Username = "user"
				target.PasswordEnv = "MISSING_ARTIFACTORY_PASSWORD"
			},
		},
		{
			name: "empty Bitbucket password secret",
			setup: func(target *artifactoryTargetConfig) {
				target.BitbucketUsername = "user"
				target.BitbucketPasswordEnv = "EMPTY_BITBUCKET_PASSWORD"
			},
			env: "EMPTY_BITBUCKET_PASSWORD",
		},
		{
			name: "literal and env Artifactory passwords",
			setup: func(target *artifactoryTargetConfig) {
				target.Username = "user"
				target.Password = "literal"
				target.PasswordEnv = "ARTIFACTORY_PASSWORD_SECRET"
			},
			env:   "ARTIFACTORY_PASSWORD_SECRET",
			value: "secret",
		},
		{
			name: "literal and env Bitbucket passwords",
			setup: func(target *artifactoryTargetConfig) {
				target.BitbucketUsername = "user"
				target.BitbucketPassword = "literal"
				target.BitbucketPasswordEnv = "BITBUCKET_PASSWORD_SECRET"
			},
			env:   "BITBUCKET_PASSWORD_SECRET",
			value: "secret",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			setBitbucketConfig(t)
			target := defaultTargetConfig()
			test.setup(&target)
			setTargetConfigs(t, target)
			if test.env != "" {
				t.Setenv(test.env, test.value)
			}
			if _, err := newArtifactoryClients(); err == nil {
				t.Fatal("newArtifactoryClients() succeeded with invalid password configuration")
			}
		})
	}
}

func TestPropertyGroupMetricNameConfiguration(t *testing.T) {
	setBitbucketConfig(t)
	t.Setenv("ARTIFACTORY_PROPERTY_VALUE_LABEL_NAME", "")

	t.Run("defaults when unset", func(t *testing.T) {
		t.Setenv("ARTIFACTORY_PROPERTY_GROUP_SIZE_METRIC_NAME", "")
		clients, err := newArtifactoryClients()
		if err != nil {
			t.Fatal(err)
		}
		if got, want := clients[0].propertyGroupMetricName, "artifactory_property_group_size_bytes"; got != want {
			t.Errorf("property group metric name = %q, want %q", got, want)
		}
	})

	t.Run("uses configured name", func(t *testing.T) {
		t.Setenv("ARTIFACTORY_PROPERTY_GROUP_SIZE_METRIC_NAME", "custom_repo_size_bytes")
		clients, err := newArtifactoryClients()
		if err != nil {
			t.Fatal(err)
		}
		if got, want := clients[0].propertyGroupMetricName, "custom_repo_size_bytes"; got != want {
			t.Errorf("property group metric name = %q, want %q", got, want)
		}
	})

	t.Run("rejects invalid name", func(t *testing.T) {
		t.Setenv("ARTIFACTORY_PROPERTY_GROUP_SIZE_METRIC_NAME", "bad metric name")
		if _, err := newArtifactoryClients(); err == nil {
			t.Fatal("newArtifactoryClients() succeeded with invalid metric name")
		}
	})

	t.Run("rejects built-in metric name", func(t *testing.T) {
		t.Setenv("ARTIFACTORY_PROPERTY_GROUP_SIZE_METRIC_NAME", "artifactory_up")
		if _, err := newArtifactoryClients(); err == nil {
			t.Fatal("newArtifactoryClients() succeeded with a built-in metric name")
		}
	})
}

func TestPropertyValueLabelNameConfiguration(t *testing.T) {
	setBitbucketConfig(t)

	t.Run("defaults when unset", func(t *testing.T) {
		t.Setenv("ARTIFACTORY_PROPERTY_VALUE_LABEL_NAME", "")
		clients, err := newArtifactoryClients()
		if err != nil {
			t.Fatal(err)
		}
		if got, want := clients[0].propertyValueLabelName, "property_value"; got != want {
			t.Errorf("property value label name = %q, want %q", got, want)
		}
	})

	t.Run("uses configured name", func(t *testing.T) {
		t.Setenv("ARTIFACTORY_PROPERTY_VALUE_LABEL_NAME", "team")
		clients, err := newArtifactoryClients()
		if err != nil {
			t.Fatal(err)
		}
		if got, want := clients[0].propertyValueLabelName, "team"; got != want {
			t.Errorf("property value label name = %q, want %q", got, want)
		}
	})

	t.Run("rejects invalid name", func(t *testing.T) {
		t.Setenv("ARTIFACTORY_PROPERTY_VALUE_LABEL_NAME", "bad label")
		if _, err := newArtifactoryClients(); err == nil {
			t.Fatal("newArtifactoryClients() succeeded with invalid label name")
		}
	})

	t.Run("rejects server label", func(t *testing.T) {
		t.Setenv("ARTIFACTORY_PROPERTY_VALUE_LABEL_NAME", "server")
		if _, err := newArtifactoryClients(); err == nil {
			t.Fatal("newArtifactoryClients() succeeded with duplicate server labels")
		}
	})
}

func TestServerLabelConfiguration(t *testing.T) {
	setBitbucketConfig(t)

	t.Run("defaults to Artifactory url", func(t *testing.T) {
		clients, err := newArtifactoryClients()
		if err != nil {
			t.Fatal(err)
		}
		if got, want := clients[0].server, "https://artifactory.example.com"; got != want {
			t.Errorf("server = %q, want %q", got, want)
		}
	})

	t.Run("uses configured override", func(t *testing.T) {
		target := defaultTargetConfig()
		target.Server = "production.example.com"
		setTargetConfigs(t, target)
		clients, err := newArtifactoryClients()
		if err != nil {
			t.Fatal(err)
		}
		if got, want := clients[0].server, "production.example.com"; got != want {
			t.Errorf("server = %q, want %q", got, want)
		}
	})

	t.Run("uses server override", func(t *testing.T) {
		target := defaultTargetConfig()
		target.Server = "production"
		setTargetConfigs(t, target)
		clients, err := newArtifactoryClients()
		if err != nil {
			t.Fatal(err)
		}
		if got, want := clients[0].server, "production"; got != want {
			t.Errorf("server = %q, want %q", got, want)
		}
	})
}

func TestMultiTargetConfiguration(t *testing.T) {
	setBitbucketConfig(t)
	firstTarget := defaultTargetConfig()
	firstTarget.Url = "https://one.example.com/"
	firstTarget.Server = "one"
	firstTarget.Token = "token-one"
	firstTarget.BitbucketBaseUrl = "https://bitbucket-one.example.com"
	firstTarget.BitbucketGroupKey = "team-one"
	firstTarget.BitbucketProjectKey = "PROJECTONE"
	firstTarget.BitbucketRepositorySlug = "repoconfig-one"
	firstTarget.BitbucketToken = "bitbucket-token-one"
	secondTarget := defaultTargetConfig()
	secondTarget.Url = "https://two.example.com"
	secondTarget.Server = "two"
	secondTarget.Token = "token-two"
	secondTarget.BitbucketBaseUrl = "https://bitbucket-two.example.com"
	secondTarget.BitbucketGroupKey = "team-two"
	secondTarget.BitbucketProjectKey = "PROJECTTWO"
	secondTarget.BitbucketRepositorySlug = "repoconfig-two"
	setTargetConfigs(t, firstTarget, secondTarget)

	clients, err := newArtifactoryClients()
	if err != nil {
		t.Fatal(err)
	}
	if len(clients) != 2 {
		t.Fatalf("configured clients = %d, want 2", len(clients))
	}
	if clients[0].baseUrl != "https://one.example.com" || clients[0].server != "one" || clients[0].token != "token-one" {
		t.Errorf("first client config = %#v", clients[0])
	}
	if clients[0].bitbucketBaseUrl != firstTarget.BitbucketBaseUrl || clients[0].bitbucketGroupKey != firstTarget.BitbucketGroupKey || clients[0].bitbucketToken != firstTarget.BitbucketToken {
		t.Errorf("first Bitbucket config = %#v", clients[0])
	}
	if clients[1].baseUrl != "https://two.example.com" || clients[1].server != "two" || clients[1].token != "token-two" {
		t.Errorf("second client config = %#v", clients[1])
	}
	if clients[1].bitbucketBaseUrl != secondTarget.BitbucketBaseUrl || clients[1].bitbucketGroupKey != secondTarget.BitbucketGroupKey || clients[1].bitbucketCache.latestCommit != "" {
		t.Errorf("second Bitbucket config = %#v", clients[1])
	}
}

func TestMultiTargetTokenEnvironmentVariable(t *testing.T) {
	setBitbucketConfig(t)
	target := defaultTargetConfig()
	target.Server = "one"
	target.TokenEnv = "ARTIFACTORY_TOKEN_ONE"
	setTargetConfigs(t, target)
	t.Setenv("ARTIFACTORY_TOKEN_ONE", "secret-token")

	clients, err := newArtifactoryClients()
	if err != nil {
		t.Fatal(err)
	}
	if got, want := clients[0].token, "secret-token"; got != want {
		t.Errorf("resolved token = %q, want configured environment value", got)
	}
}

func TestMultiTargetTokenEnvironmentVariableMustBeSet(t *testing.T) {
	setBitbucketConfig(t)
	target := defaultTargetConfig()
	target.TokenEnv = "MISSING_ARTIFACTORY_TOKEN"
	setTargetConfigs(t, target)
	t.Setenv("MISSING_ARTIFACTORY_TOKEN", "")
	if _, err := newArtifactoryClients(); err == nil {
		t.Fatal("newArtifactoryClients() succeeded with an unset token environment variable")
	}
}

func TestMetricsHandlerAggregatesRepositorySizesByBitbucketCache(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-token" {
			t.Errorf("authorization header = %q, want bearer token", r.Header.Get("Authorization"))
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/artifactory/api/storageinfo":
			_, _ = w.Write([]byte(`{"repositoriesSummaryList":[{"repoKey":"repo-one","repoType":"LOCAL","usedSpace":"ignored","usedSpaceInBytes":1536},{"repoKey":"repo-two","repoType":"REMOTE","usedSpaceInBytes":2097152},{"repoKey":"repo-three","repoType":"LOCAL","usedSpaceInBytes":42},{"repoKey":"repo-four","repoType":"LOCAL","usedSpaceInBytes":5120},{"repoKey":"repo-five","repoType":"REMOTE","usedSpaceInBytes":1048576},{"repoKey":"auto-trashcan","repoType":"NA","usedSpaceInBytes":128000},{"repoKey":"jfrog-support-bundle","repoType":"NA","usedSpaceInBytes":64000},{"repoKey":"TOTAL","repoType":"NA","usedSpaceInBytes":3344426}]}`))
		default:
			t.Errorf("unexpected request path %q", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	client := &artifactoryClient{
		baseUrl:                 server.URL,
		server:                  "test-server",
		bitbucketBaseUrl:        server.URL,
		bitbucketGroupKey:       "team",
		propertyGroupMetricName: "custom_repo_size_bytes",
		propertyValueLabelName:  "team",
		token:                   "test-token",
		bitbucketToken:          "test-token",
		http:                    server.Client(),
		bitbucketCache: &bitbucketCache{
			latestCommit: "commit-one",
			values: map[string][]string{
				"repo-one":   {"blue", "green"},
				"repo-two":   {"blue", "yellow"},
				"repo-three": {"green"},
				"repo-four":  nil,
				"repo-five":  nil,
			},
		},
	}
	secondClient := *client
	secondClient.server = "test-server-two"
	secondClient.bitbucketCache = &bitbucketCache{
		latestCommit: client.bitbucketCache.latestCommit,
		values:       client.bitbucketCache.values,
	}
	recorder := httptest.NewRecorder()
	handleMetrics(recorder, httptest.NewRequest(http.MethodGet, "/metrics", nil), []*artifactoryClient{client, &secondClient})
	if recorder.Code != http.StatusOK {
		t.Fatalf("metrics status = %d, want %d", recorder.Code, http.StatusOK)
	}
	if got, want := recorder.Header().Get("Content-Type"), "text/plain; version=0.0.4; charset=utf-8"; got != want {
		t.Errorf("metrics content type = %q, want %q", got, want)
	}
	body := recorder.Body.String()
	for _, line := range []string{
		"# HELP custom_repo_size_bytes Repository storage grouped by a value from Bitbucket yaml, in bytes.",
		"# TYPE custom_repo_size_bytes gauge",
		"# HELP artifactory_up Whether the most recent Artifactory storage request succeeded.",
		fmt.Sprintf(`custom_repo_size_bytes{server="test-server",team="blue"} %g`, 1.5*1024+2*1024*1024),
		fmt.Sprintf(`custom_repo_size_bytes{server="test-server",team="green"} %g`, 1.5*1024+42.0),
		fmt.Sprintf(`custom_repo_size_bytes{server="test-server",team="yellow"} %g`, 2.0*1024*1024),
		fmt.Sprintf(`artifactory_repository_size_missing_property_bytes{server="test-server"} %g`, 5*1024.0+1024*1024),
		fmt.Sprintf(`artifactory_repository_special_size_bytes{server="test-server",repoKey="TOTAL"} %g`, 3344426.0),
		fmt.Sprintf(`artifactory_repository_special_size_bytes{server="test-server",repoKey="auto-trashcan"} %g`, 128000.0),
		fmt.Sprintf(`artifactory_repository_special_size_bytes{server="test-server",repoKey="jfrog-support-bundle"} %g`, 64000.0),
		`artifactory_up{server="test-server"} 1`,
		fmt.Sprintf(`custom_repo_size_bytes{server="test-server-two",team="blue"} %g`, 1.5*1024+2*1024*1024),
		fmt.Sprintf(`custom_repo_size_bytes{server="test-server-two",team="green"} %g`, 1.5*1024+42.0),
		fmt.Sprintf(`custom_repo_size_bytes{server="test-server-two",team="yellow"} %g`, 2.0*1024*1024),
		fmt.Sprintf(`artifactory_repository_size_missing_property_bytes{server="test-server-two"} %g`, 5*1024.0+1024*1024),
		`artifactory_up{server="test-server-two"} 1`,
		`artifactory_scrape_timestamp_seconds{server="test-server"} `,
	} {
		if !strings.Contains(body, line) {
			t.Errorf("metrics output missing %q:\n%s", line, body)
		}
	}
}

func TestMetricSampleEscaping(t *testing.T) {
	got := formatMetricSample("test_metric", []metricLabel{{name: "label", value: "quote\" slash\\ line\n"}}, 1.5)
	if want := "test_metric{label=\"quote\\\" slash\\\\ line\\n\"} 1.5\n"; got != want {
		t.Errorf("formatMetricSample() = %q, want %q", got, want)
	}
	if got, want := escapeMetricHelp("help\\text\nnext"), "help\\\\text\\nnext"; got != want {
		t.Errorf("escapeMetricHelp() = %q, want %q", got, want)
	}
}

func TestFetchBitbucketValuesLogsProgress(t *testing.T) {
	var mu sync.Mutex
	active := 0
	maxActive := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		active++
		if active > maxActive {
			maxActive = active
		}
		mu.Unlock()

		time.Sleep(5 * time.Millisecond)

		mu.Lock()
		active--
		mu.Unlock()
		_, _ = io.WriteString(w, "team: \"(blue), [green]; blue\"\n")
	}))
	defer server.Close()

	client := &artifactoryClient{
		bitbucketBaseUrl:        server.URL,
		bitbucketGroupKey:       "team",
		bitbucketProjectKey:     "PROJ",
		bitbucketRepositorySlug: "repo-config",
		http:                    server.Client(),
	}
	repositories := make([]repositorySummary, 100)
	for i := range repositories {
		repositories[i] = repositorySummary{Key: fmt.Sprintf("repo-%d", i), Type: "LOCAL"}
	}

	var output bytes.Buffer
	originalLogger := slog.Default()
	slog.SetDefault(newJsonLogger(&output))
	defer slog.SetDefault(originalLogger)

	values, fetches, fetchErr := client.fetchBitbucketValues(repositories)
	if fetchErr != nil {
		t.Fatal(fetchErr)
	}
	if !strings.Contains(output.String(), `"msg":"bitbucket repository fetch progress","completed":100`) {
		t.Errorf("progress log missing JSON progress line: %s", output.String())
	}
	if !strings.Contains(output.String(), `"msg":"bitbucket repository fetch batch completed"`) ||
		!strings.Contains(output.String(), `"attempted":100`) ||
		!strings.Contains(output.String(), `"succeeded":100`) ||
		!strings.Contains(output.String(), `"failed":0`) ||
		!strings.Contains(output.String(), `"duration"`) {
		t.Errorf("completion log missing batch counters or duration: %s", output.String())
	}
	if fetches != 100 || len(values["repo-0"]) != 2 || values["repo-0"][0] != "blue" || values["repo-0"][1] != "green" || len(values["repo-99"]) != 2 || values["repo-99"][0] != "blue" || values["repo-99"][1] != "green" {
		t.Errorf("fetch results = values %v, fetches %d", values, fetches)
	}
	if maxActive < 2 || maxActive > bitbucketFetchConcurrency {
		t.Errorf("maximum concurrent requests = %d, want between 2 and %d", maxActive, bitbucketFetchConcurrency)
	}
}

func TestBitbucketGroupValueRetriesFailures(t *testing.T) {
	var attempts int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		attempts++
		if attempts < bitbucketFetchAttempts {
			http.Error(w, "temporary failure", http.StatusInternalServerError)
			return
		}
		_, _ = io.WriteString(w, "team: \"(blue), [green]; blue\"\n")
	}))
	defer server.Close()

	client := &artifactoryClient{
		bitbucketBaseUrl:        server.URL,
		bitbucketGroupKey:       "team",
		bitbucketProjectKey:     "PROJ",
		bitbucketRepositorySlug: "repo-config",
		http:                    server.Client(),
	}
	value, err := client.bitbucketGroupValue("repo")
	if err != nil {
		t.Fatal(err)
	}
	if got, want := value, []string{"blue", "green"}; !slices.Equal(got, want) {
		t.Errorf("group value = %q, want %q", got, want)
	}
	if attempts != bitbucketFetchAttempts {
		t.Errorf("attempts = %d, want %d", attempts, bitbucketFetchAttempts)
	}
}

func TestBitbucketGroupValueSupportsYAMLList(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "# team: ignored\nteam: # inline comment\n  - \"(blue), [green]\" # inline comment\n- blue\n- \"[yellow]; green\"\n")
	}))
	defer server.Close()

	client := &artifactoryClient{
		bitbucketBaseUrl:        server.URL,
		bitbucketGroupKey:       "team",
		bitbucketProjectKey:     "PROJ",
		bitbucketRepositorySlug: "repo-config",
		http:                    server.Client(),
	}
	value, err := client.bitbucketGroupValue("repo")
	if err != nil {
		t.Fatal(err)
	}
	if got, want := value, []string{"blue", "green", "yellow"}; !slices.Equal(got, want) {
		t.Errorf("group value = %q, want %q", got, want)
	}
}

func makeWebhookRequest(body string, credentials webhookCredentials) *http.Request {
	request := httptest.NewRequest(http.MethodPost, "/bitbucket/webhook", strings.NewReader(body))
	request.SetBasicAuth(credentials.username, credentials.password)
	return request
}

func TestWebhookCredentialsFromEnv(t *testing.T) {
	t.Setenv("BITBUCKET_WEBHOOK_USERNAME", "")
	t.Setenv("BITBUCKET_WEBHOOK_PASSWORD", "")
	if _, err := webhookCredentialsFromEnv(); err == nil {
		t.Fatal("webhookCredentialsFromEnv() succeeded without credentials")
	}

	t.Setenv("BITBUCKET_WEBHOOK_USERNAME", "webhook-user")
	t.Setenv("BITBUCKET_WEBHOOK_PASSWORD", "webhook-password")
	credentials, err := webhookCredentialsFromEnv()
	if err != nil {
		t.Fatal(err)
	}
	if credentials.username != "webhook-user" || credentials.password != "webhook-password" {
		t.Errorf("webhook credentials = %#v", credentials)
	}
}

func TestBitbucketWebhookRejectsUnauthorizedRequests(t *testing.T) {
	credentials := webhookCredentials{username: "webhook-user", password: "webhook-password"}
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPost, "/bitbucket/webhook", strings.NewReader(`{}`))
	handleBitbucketWebhook(recorder, request, nil, credentials)
	if recorder.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated webhook status = %d, want %d", recorder.Code, http.StatusUnauthorized)
	}
	if got, want := recorder.Header().Get("WWW-Authenticate"), `Basic realm="bitbucket-webhook"`; got != want {
		t.Errorf("WWW-Authenticate = %q, want %q", got, want)
	}
}

func TestBitbucketWebhookLogsJsonPayload(t *testing.T) {
	var output bytes.Buffer
	originalLogger := slog.Default()
	slog.SetDefault(newJsonLogger(&output))
	defer slog.SetDefault(originalLogger)

	credentials := webhookCredentials{username: "webhook-user", password: "webhook-password"}
	payload := `{"repository":{"slug":"repo-config","project":{"key":"PROJ"}},"changes":[]}`
	recorder := httptest.NewRecorder()
	handleBitbucketWebhook(recorder, makeWebhookRequest(payload, credentials), nil, credentials)

	if recorder.Code != http.StatusAccepted {
		t.Fatalf("webhook status = %d, want %d", recorder.Code, http.StatusAccepted)
	}
	logged := output.String()
	if !strings.Contains(logged, `"msg":"bitbucket webhook received"`) ||
		!strings.Contains(logged, `"payload":{`) ||
		!strings.Contains(logged, `"slug":"repo-config"`) {
		t.Fatalf("webhook log does not contain JSON payload: %s", logged)
	}
}

func TestBitbucketCacheInitializationAndWebhookRefresh(t *testing.T) {
	requestCounts := make(map[string]int)
	var requestCountsMu sync.Mutex
	requestCountSnapshot := func() map[string]int {
		requestCountsMu.Lock()
		defer requestCountsMu.Unlock()
		snapshot := make(map[string]int, len(requestCounts))
		for path, count := range requestCounts {
			snapshot[path] = count
		}
		return snapshot
	}
	groupValue := "blue"
	failRepositoryTwo := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestCountsMu.Lock()
		requestCounts[r.URL.Path]++
		requestCountsMu.Unlock()
		switch r.URL.Path {
		case "/rest/api/latest/projects/PROJ/repos/repo-config/branches":
			if r.URL.Query().Get("start") == "0" {
				_, _ = io.WriteString(w, `{"isLastPage":false,"nextPageStart":25,"values":[{"displayId":"feature","isDefault":false,"latestCommit":"other-commit"}]}`)
				return
			}
			_, _ = io.WriteString(w, `{"isLastPage":true,"values":[{"displayId":"main","isDefault":true,"latestCommit":"initial-commit"}]}`)
		case "/artifactory/api/storageinfo":
			_, _ = io.WriteString(w, `{"repositoriesSummaryList":[{"repoKey":"repo-one","repoType":"LOCAL","usedSpaceInBytes":10},{"repoKey":"repo-two","repoType":"REMOTE","usedSpaceInBytes":20},{"repoKey":"TOTAL","repoType":"NA","usedSpaceInBytes":30}]}`)
		case "/rest/api/latest/projects/PROJ/repos/repo-config/raw/repos/repo-one.yaml":
			_, _ = io.WriteString(w, "team: "+groupValue+"\n")
		case "/rest/api/latest/projects/PROJ/repos/repo-config/raw/repos/repo-two.yaml":
			if failRepositoryTwo {
				http.Error(w, "temporary failure", http.StatusInternalServerError)
				return
			}
			http.NotFound(w, r)
		default:
			t.Errorf("unexpected request path %q", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	client := &artifactoryClient{
		baseUrl:                 server.URL,
		bitbucketBaseUrl:        server.URL,
		bitbucketGroupKey:       "team",
		bitbucketProjectKey:     "PROJ",
		bitbucketRepositorySlug: "repo-config",
		http:                    server.Client(),
		bitbucketCache:          &bitbucketCache{},
	}
	clients := []*artifactoryClient{client}
	webhookAuth := webhookCredentials{username: "webhook-user", password: "webhook-password"}
	if err := initializeBitbucketCaches(clients); err != nil {
		t.Fatal(err)
	}
	if got, want := client.bitbucketCache.latestCommit, "initial-commit"; got != want {
		t.Errorf("initial latest commit = %q, want %q", got, want)
	}
	repositories := []repositorySummary{{Key: "repo-one", Type: "LOCAL"}, {Key: "repo-two", Type: "REMOTE"}, {Key: "TOTAL", Type: "NA"}}
	for range 2 {
		values := client.bitbucketGroupValues(repositories)
		if got, want := values["repo-one"], []string{"blue"}; !slices.Equal(got, want) {
			t.Errorf("cached group value = %q, want %q", got, want)
		}
		if _, exists := values["repo-two"]; exists {
			t.Error("missing bitbucket value unexpectedly had a group")
		}
	}
	startupRequestCounts := requestCountSnapshot()
	if startupRequestCounts["/rest/api/latest/projects/PROJ/repos/repo-config/branches"] != 2 || startupRequestCounts["/rest/api/latest/projects/PROJ/repos/repo-config/raw/repos/repo-one.yaml"] != 1 || startupRequestCounts["/rest/api/latest/projects/PROJ/repos/repo-config/raw/repos/repo-two.yaml"] != 1 {
		t.Errorf("startup requests = %#v, want one initial load per bitbucket url", startupRequestCounts)
	}

	groupValue = "green"
	defaultBranchUpdate := `{"repository":{"slug":"repo-config","project":{"key":"PROJ"}},"changes":[{"ref":{"displayId":"main","type":"BRANCH"},"toHash":"commit-two"}]}`
	recorder := httptest.NewRecorder()
	handleBitbucketWebhook(recorder, makeWebhookRequest(defaultBranchUpdate, webhookAuth), clients, webhookAuth)
	if recorder.Code != http.StatusOK {
		t.Fatalf("default-branch webhook status = %d, want %d: %s", recorder.Code, http.StatusOK, recorder.Body.String())
	}
	if got, want := client.bitbucketCache.latestCommit, "commit-two"; got != want {
		t.Errorf("updated latest commit = %q, want %q", got, want)
	}
	if got, want := client.bitbucketCache.values["repo-one"], []string{"green"}; !slices.Equal(got, want) {
		t.Errorf("updated group value = %q, want %q", got, want)
	}
	refreshRequestCounts := requestCountSnapshot()
	if refreshRequestCounts["/rest/api/latest/projects/PROJ/repos/repo-config/branches"] != 2 || refreshRequestCounts["/rest/api/latest/projects/PROJ/repos/repo-config/raw/repos/repo-one.yaml"] != 2 || refreshRequestCounts["/rest/api/latest/projects/PROJ/repos/repo-config/raw/repos/repo-two.yaml"] != 2 {
		t.Errorf("requests after webhook = %#v, want one yaml refresh and no version polling", refreshRequestCounts)
	}

	duplicateWebhook := httptest.NewRecorder()
	handleBitbucketWebhook(duplicateWebhook, makeWebhookRequest(defaultBranchUpdate, webhookAuth), clients, webhookAuth)
	if duplicateWebhook.Code != http.StatusOK {
		t.Fatalf("duplicate webhook status = %d, want %d", duplicateWebhook.Code, http.StatusOK)
	}
	duplicateRequestCounts := requestCountSnapshot()
	if duplicateRequestCounts["/rest/api/latest/projects/PROJ/repos/repo-config/raw/repos/repo-one.yaml"] != 2 {
		t.Errorf("duplicate webhook caused another bitbucket request: %#v", duplicateRequestCounts)
	}

	unrelated := `{"repository":{"slug":"repo-config","project":{"key":"OTHER"}},"changes":[{"ref":{"displayId":"master","type":"BRANCH"},"toHash":"commit-three"}]}`
	ignored := httptest.NewRecorder()
	handleBitbucketWebhook(ignored, makeWebhookRequest(unrelated, webhookAuth), clients, webhookAuth)
	if ignored.Code != http.StatusAccepted {
		t.Errorf("unrelated webhook status = %d, want %d", ignored.Code, http.StatusAccepted)
	}
	wrongBranch := `{"repository":{"slug":"repo-config","project":{"key":"PROJ"}},"changes":[{"ref":{"displayId":"feature","type":"BRANCH"},"toHash":"commit-four"},{"ref":{"displayId":"main","type":"TAG"},"toHash":"commit-five"}]}`
	ignored = httptest.NewRecorder()
	handleBitbucketWebhook(ignored, makeWebhookRequest(wrongBranch, webhookAuth), clients, webhookAuth)
	ignoredRequestCounts := requestCountSnapshot()
	if ignored.Code != http.StatusAccepted || ignoredRequestCounts["/rest/api/latest/projects/PROJ/repos/repo-config/raw/repos/repo-one.yaml"] != 2 {
		t.Errorf("non-master webhook was not ignored: status=%d requests=%#v", ignored.Code, ignoredRequestCounts)
	}

	failRepositoryTwo = true
	failedRefresh := `{"repository":{"slug":"repo-config","project":{"key":"PROJ"}},"changes":[{"ref":{"displayId":"main","type":"BRANCH"},"toHash":"commit-six"}]}`
	failed := httptest.NewRecorder()
	handleBitbucketWebhook(failed, makeWebhookRequest(failedRefresh, webhookAuth), clients, webhookAuth)
	if failed.Code != http.StatusBadGateway {
		t.Errorf("failed refresh status = %d, want %d", failed.Code, http.StatusBadGateway)
	}
	if got, want := client.bitbucketCache.latestCommit, "commit-two"; got != want {
		t.Errorf("latest commit after failed refresh = %q, want %q", got, want)
	}
}

func TestBitbucketCacheVersionAuthentication(t *testing.T) {
	tests := []struct {
		name     string
		token    string
		username string
		password string
		wantAuth string
	}{
		{name: "anonymous"},
		{name: "bearer", token: "bitbucket-token", wantAuth: "Bearer bitbucket-token"},
		{name: "basic", username: "bitbucket-user", password: "bitbucket-password", wantAuth: "Basic Yml0YnVja2V0LXVzZXI6Yml0YnVja2V0LXBhc3N3b3Jk"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if got := r.Header.Get("Authorization"); got != test.wantAuth {
					t.Errorf("authorization = %q, want %q", got, test.wantAuth)
				}
				if r.URL.Path == "/rest/api/latest/projects/PROJ/repos/repo-config/raw/repos/repo.yaml" {
					_, _ = io.WriteString(w, "team: blue\n")
					return
				}
				_, _ = io.WriteString(w, `{"isLastPage":true,"values":[{"displayId":"main","isDefault":true,"latestCommit":"v1"}]}`)
			}))
			defer server.Close()

			client := &artifactoryClient{
				bitbucketBaseUrl:        server.URL,
				bitbucketGroupKey:       "team",
				bitbucketProjectKey:     "PROJ",
				bitbucketRepositorySlug: "repo-config",
				bitbucketToken:          test.token,
				bitbucketUsername:       test.username,
				bitbucketPassword:       test.password,
				token:                   "artifactory-token-must-not-be-used",
				username:                "artifactory-user-must-not-be-used",
				password:                "artifactory-password-must-not-be-used",
				http:                    server.Client(),
			}
			if _, err := client.bitbucketGroupValue("repo"); err != nil {
				t.Fatal(err)
			}
			if _, _, err := client.bitbucketLatestCommit(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestRequestLoggingHandlerLogsDurationAndStats(t *testing.T) {
	var output bytes.Buffer
	originalLogger := slog.Default()
	slog.SetDefault(newJsonLogger(&output))
	defer slog.SetDefault(originalLogger)

	client := &artifactoryClient{
		bitbucketCache: &bitbucketCache{
			stats: bitbucketCacheStats{
				repositoriesSeen:     4,
				repositoriesEligible: 3,
				commitChecks:         2,
				hits:                 1,
				misses:               2,
				refreshes:            1,
				bitbucketFetches:     2,
			},
		},
	}
	handler := requestLoggingHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}), []*artifactoryClient{client})
	handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/metrics", nil))

	for _, expected := range []string{
		`"method":"GET"`, `"path":"/metrics"`, `"duration"`, `"bitbucket_cache_targets":"1/1"`,
		`"repositories_seen_total":4`, `"repositories_eligible_total":3`, `"bitbucket_commit_checks_total":2`,
		`"bitbucket_cache_hits_total":1`, `"bitbucket_cache_misses_total":2`, `"bitbucket_cache_refreshes_total":1`,
		`"bitbucket_fetches_total":2`, `"bitbucket_cache_errors_total":0`,
		`"incoming_requests_total"`, `"outgoing_artifactory_requests_total"`, `"outgoing_bitbucket_requests_total"`,
	} {
		if !strings.Contains(output.String(), expected) {
			t.Errorf("request log %q does not contain %q", output.String(), expected)
		}
	}
}

func TestOutboundRequestLogging(t *testing.T) {
	var output bytes.Buffer
	originalLogger := slog.Default()
	slog.SetDefault(slog.New(lifetimeCountersHandler{
		Handler: slog.NewJSONHandler(&output, &slog.HandlerOptions{Level: slog.LevelDebug}),
	}))
	defer slog.SetDefault(originalLogger)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer server.Close()

	client := &artifactoryClient{server: "metrics-target", http: server.Client()}
	for _, test := range []struct {
		service string
		path    string
	}{
		{service: "artifactory", path: "/storageinfo"},
		{service: "bitbucket", path: "/branches"},
	} {
		req, err := http.NewRequest(http.MethodGet, server.URL+test.path, nil)
		if err != nil {
			t.Fatal(err)
		}
		logsBeforeRequest := strings.Count(output.String(), "outbound_http_request")
		resp, err := client.doRequest(req, test.service)
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.Count(output.String(), "outbound_http_request"); got != logsBeforeRequest {
			t.Fatalf("outbound request logged before response body close: %s", output.String())
		}
		resp.Body.Close()
		if got := strings.Count(output.String(), "outbound_http_request"); got != logsBeforeRequest+1 {
			t.Fatalf("outbound request log count after close = %d, want %d", got, logsBeforeRequest+1)
		}
	}

	logged := output.String()
	if got := strings.Count(logged, "outbound_http_request"); got != 2 {
		t.Fatalf("outbound request log count = %d, want 2: %s", got, logged)
	}
	for _, expected := range []string{
		`"service":"artifactory"`, `"service":"bitbucket"`, `"target":"metrics-target"`,
		`"method":"GET"`, `"path":"/storageinfo"`, `"path":"/branches"`,
		`"duration"`, `"status":"503 Service Unavailable"`, `"error":""`,
		`"incoming_requests_total"`, `"outgoing_artifactory_requests_total"`, `"outgoing_bitbucket_requests_total"`,
	} {
		if !strings.Contains(logged, expected) {
			t.Errorf("outbound request logs %q do not contain %q", logged, expected)
		}
	}
}

func TestOutboundRequestLoggingUsesErrorLevelForFailures(t *testing.T) {
	var output bytes.Buffer
	originalLogger := slog.Default()
	slog.SetDefault(newJsonLogger(&output))
	defer slog.SetDefault(originalLogger)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "failure", http.StatusBadGateway)
	}))
	defer server.Close()

	client := &artifactoryClient{server: "metrics-target", http: server.Client()}
	req, err := http.NewRequest(http.MethodGet, server.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.doRequest(req, "bitbucket")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()

	logged := output.String()
	if !strings.Contains(logged, `"level":"ERROR"`) ||
		!strings.Contains(logged, `"msg":"outbound_http_request failed"`) ||
		!strings.Contains(logged, `"status":"502 Bad Gateway"`) {
		t.Fatalf("failure log = %q", logged)
	}
}
