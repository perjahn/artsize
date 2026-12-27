package main

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode"
)

type storageInfo struct {
	Repositories []repositorySummary `json:"repositoriesSummaryList"`
}

type repositorySummary struct {
	Key              string      `json:"repoKey"`
	Type             string      `json:"repoType"`
	UsedSpaceInBytes json.Number `json:"usedSpaceInBytes"`
}

type artifactoryTargetConfig struct {
	Url                     string `json:"url"`
	Server                  string `json:"server"`
	Token                   string `json:"token"`
	TokenEnv                string `json:"tokenEnv"`
	Username                string `json:"username"`
	Password                string `json:"password"`
	PasswordEnv             string `json:"passwordEnv"`
	BitbucketBaseUrl        string `json:"bitbucketBaseUrl"`
	BitbucketGroupKey       string `json:"bitbucketGroupKey"`
	BitbucketToken          string `json:"bitbucketToken"`
	BitbucketTokenEnv       string `json:"bitbucketTokenEnv"`
	BitbucketUsername       string `json:"bitbucketUsername"`
	BitbucketPassword       string `json:"bitbucketPassword"`
	BitbucketPasswordEnv    string `json:"bitbucketPasswordEnv"`
	BitbucketProjectKey     string `json:"bitbucketProjectKey"`
	BitbucketRepositorySlug string `json:"bitbucketRepositorySlug"`
}

type targetCredentials struct {
	token       string
	tokenEnv    string
	username    string
	password    string
	passwordEnv string
}

type bitbucketCache struct {
	refreshMu     sync.Mutex
	mu            sync.Mutex
	defaultBranch string
	latestCommit  string
	values        map[string][]string
	stats         bitbucketCacheStats
}

type bitbucketCacheStats struct {
	repositoriesSeen      uint64
	repositoriesEligible  uint64
	ungroupedRepositories uint64
	commitChecks          uint64
	hits                  uint64
	misses                uint64
	refreshes             uint64
	bitbucketFetches      uint64
	errors                uint64
}

type bitbucketWebhookPayload struct {
	Repository struct {
		Slug    string `json:"slug"`
		Project struct {
			Key string `json:"key"`
		} `json:"project"`
	} `json:"repository"`
	Changes []struct {
		Ref struct {
			DisplayID string `json:"displayId"`
			Type      string `json:"type"`
		} `json:"ref"`
		ToHash string `json:"toHash"`
	} `json:"changes"`
}

type webhookCredentials struct {
	username string
	password string
}

type artifactoryClient struct {
	baseUrl                 string
	server                  string
	bitbucketBaseUrl        string
	bitbucketGroupKey       string
	bitbucketToken          string
	bitbucketUsername       string
	bitbucketPassword       string
	bitbucketProjectKey     string
	bitbucketRepositorySlug string
	propertyGroupMetricName string
	propertyValueLabelName  string
	token                   string
	username                string
	password                string
	http                    *http.Client
	bitbucketCache          *bitbucketCache
}

type metricFamily struct {
	name    string
	help    string
	samples []string
}

type metricLabel struct {
	name  string
	value string
}

var prometheusMetricNamePattern = regexp.MustCompile(`^[a-zA-Z_:][a-zA-Z0-9_:]*$`)
var prometheusLabelNamePattern = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)

const bitbucketFetchConcurrency = 4
const bitbucketFetchAttempts = 3
const bitbucketFetchRetryDelay = 100 * time.Millisecond

var incomingRequestsTotal atomic.Uint64
var outgoingArtifactoryRequestsTotal atomic.Uint64
var outgoingBitbucketRequestsTotal atomic.Uint64

type lifetimeCountersHandler struct {
	slog.Handler
}

func (h lifetimeCountersHandler) Handle(ctx context.Context, record slog.Record) error {
	record.AddAttrs(
		slog.Uint64("incoming_requests_total", incomingRequestsTotal.Load()),
		slog.Uint64("outgoing_artifactory_requests_total", outgoingArtifactoryRequestsTotal.Load()),
		slog.Uint64("outgoing_bitbucket_requests_total", outgoingBitbucketRequestsTotal.Load()),
	)
	return h.Handler.Handle(ctx, record)
}

func (h lifetimeCountersHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return lifetimeCountersHandler{Handler: h.Handler.WithAttrs(attrs)}
}

func (h lifetimeCountersHandler) WithGroup(name string) slog.Handler {
	return lifetimeCountersHandler{Handler: h.Handler.WithGroup(name)}
}

func newJsonLogger(writer io.Writer) *slog.Logger {
	return slog.New(lifetimeCountersHandler{
		Handler: slog.NewJSONHandler(writer, nil),
	})
}

func main() {
	slog.SetDefault(newJsonLogger(os.Stderr))

	clients, err := newArtifactoryClients()
	if err != nil {
		fatal(err)
	}
	webhookAuth, err := webhookCredentialsFromEnv()
	if err != nil {
		fatal(err)
	}
	if err := initializeBitbucketCaches(clients); err != nil {
		fatal(err)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/metrics", func(w http.ResponseWriter, r *http.Request) {
		handleMetrics(w, r, clients)
	})
	mux.HandleFunc("/bitbucket/webhook", func(w http.ResponseWriter, r *http.Request) {
		handleBitbucketWebhook(w, r, clients, webhookAuth)
	})
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "ok\n")
	})

	addr := os.Getenv("LISTEN_ADDR")
	if addr == "" {
		addr = ":9657"
	}
	server := &http.Server{Addr: addr, Handler: requestLoggingHandler(mux, clients), ReadHeaderTimeout: 5 * time.Second}

	shutdownSignals := make(chan os.Signal, 1)
	signal.Notify(shutdownSignals, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(shutdownSignals)
	go func() {
		<-shutdownSignals
		if err := server.Close(); err != nil {
			slog.Error("server close failed", "error", err)
		}
	}()

	slog.Info("serving metrics", "address", addr)
	if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		fatal(err)
	}
}

func fatal(err error) {
	slog.Error("fatal error", "error", err)
	os.Exit(1)
}

func webhookCredentialsFromEnv() (webhookCredentials, error) {
	credentials := webhookCredentials{
		username: os.Getenv("BITBUCKET_WEBHOOK_USERNAME"),
		password: os.Getenv("BITBUCKET_WEBHOOK_PASSWORD"),
	}
	if strings.TrimSpace(credentials.username) == "" || credentials.password == "" {
		return webhookCredentials{}, errors.New("BITBUCKET_WEBHOOK_USERNAME and BITBUCKET_WEBHOOK_PASSWORD are required")
	}
	return credentials, nil
}

func handleBitbucketWebhook(w http.ResponseWriter, r *http.Request, clients []*artifactoryClient, credentials webhookCredentials) {
	username, password, hasCredentials := r.BasicAuth()
	usernameMatches := subtle.ConstantTimeCompare([]byte(username), []byte(credentials.username))
	passwordMatches := subtle.ConstantTimeCompare([]byte(password), []byte(credentials.password))
	if !hasCredentials || usernameMatches&passwordMatches != 1 {
		w.Header().Set("WWW-Authenticate", `Basic realm="bitbucket-webhook"`)
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	rawPayload, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 10<<20))
	if err != nil {
		http.Error(w, "invalid bitbucket webhook payload", http.StatusBadRequest)
		return
	}
	var payload bitbucketWebhookPayload
	if err := json.Unmarshal(rawPayload, &payload); err != nil {
		http.Error(w, "invalid bitbucket webhook payload", http.StatusBadRequest)
		return
	}
	slog.Info("bitbucket webhook received", "payload", json.RawMessage(rawPayload))

	updatedTargets := 0
	matchedChange := false
	for _, client := range clients {
		if payload.Repository.Slug != client.bitbucketRepositorySlug || payload.Repository.Project.Key != client.bitbucketProjectKey {
			continue
		}
		client.bitbucketCache.mu.Lock()
		defaultBranch := client.bitbucketCache.defaultBranch
		client.bitbucketCache.mu.Unlock()
		latestCommit := ""
		for _, change := range payload.Changes {
			if change.Ref.DisplayID == defaultBranch && change.Ref.Type == "BRANCH" && change.ToHash != "" {
				latestCommit = change.ToHash
			}
		}
		if latestCommit == "" {
			continue
		}
		matchedChange = true
		updated, err := client.refreshBitbucketCache(latestCommit)
		if err != nil {
			slog.Error("bitbucket cache refresh failed",
				"project", client.bitbucketProjectKey,
				"repository", client.bitbucketRepositorySlug,
				"error", err)
			http.Error(w, "bitbucket cache refresh failed", http.StatusBadGateway)
			return
		}
		if updated {
			updatedTargets++
		}
	}

	w.Header().Set("Content-Type", "application/json")
	if !matchedChange {
		w.WriteHeader(http.StatusAccepted)
		_ = json.NewEncoder(w).Encode(map[string]any{"updatedTargets": updatedTargets, "ignored": true})
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]int{"updatedTargets": updatedTargets})
}

func initializeBitbucketCaches(clients []*artifactoryClient) error {
	for _, client := range clients {
		if err := client.initializeBitbucketCache(); err != nil {
			return fmt.Errorf("initialize bitbucket cache for server %q: %w", client.server, err)
		}
	}
	return nil
}

func countEligibleRepositories(repositories []repositorySummary) uint64 {
	var eligible uint64
	for _, repository := range repositories {
		if repository.Type != "NA" {
			eligible++
		}
	}
	return eligible
}

func countUngroupedRepositories(repositories []repositorySummary, values map[string][]string) uint64 {
	var ungrouped uint64
	for _, repository := range repositories {
		if repository.Type != "NA" && len(values[repository.Key]) == 0 {
			ungrouped++
		}
	}
	return ungrouped
}

func splitBitbucketGroupValues(value string) []string {
	seen := make(map[string]struct{})
	values := make([]string, 0)
	for _, field := range strings.FieldsFunc(value, func(r rune) bool {
		return r == ',' || r == ';'
	}) {
		field = trimNonAlphanumeric(field)
		if field == "" {
			continue
		}
		if _, exists := seen[field]; exists {
			continue
		}
		seen[field] = struct{}{}
		values = append(values, field)
	}
	return values
}

func stripHashComment(value string) string {
	var quote rune
	escaped := false
	for index, character := range value {
		if quote == '"' && escaped {
			escaped = false
			continue
		}
		if quote == '"' && character == '\\' {
			escaped = true
			continue
		}
		if character == '\'' || character == '"' {
			switch quote {
			case 0:
				quote = character
			case character:
				quote = 0
			}
			continue
		}
		if character == '#' && quote == 0 {
			return value[:index]
		}
	}
	return value
}

func parseBitbucketGroupValues(body []byte, key string) []string {
	lines := strings.Split(string(body), "\n")
	var values []string
	for index, line := range lines {
		if strings.TrimSpace(stripHashComment(line)) == "" {
			continue
		}
		if strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t") {
			continue
		}

		prefix := key + ":"
		if !strings.HasPrefix(line, prefix) {
			continue
		}

		fieldValue := strings.TrimSpace(stripHashComment(strings.TrimPrefix(line, prefix)))
		values = append(values, splitBitbucketGroupValues(fieldValue)...)
		for _, followingLine := range lines[index+1:] {
			commentFreeLine := strings.TrimSpace(stripHashComment(followingLine))
			if commentFreeLine == "" {
				continue
			}
			if !strings.HasPrefix(commentFreeLine, "-") {
				break
			}
			item := strings.TrimSpace(strings.TrimPrefix(commentFreeLine, "-"))
			values = append(values, splitBitbucketGroupValues(item)...)
		}
		break
	}
	return deduplicateBitbucketGroupValues(values)
}

func deduplicateBitbucketGroupValues(values []string) []string {
	seen := make(map[string]struct{}, len(values))
	deduplicated := make([]string, 0, len(values))
	for _, value := range values {
		if _, exists := seen[value]; exists {
			continue
		}
		seen[value] = struct{}{}
		deduplicated = append(deduplicated, value)
	}
	return deduplicated
}

func trimNonAlphanumeric(value string) string {
	return strings.TrimFunc(value, func(character rune) bool {
		return !unicode.IsLetter(character) && !unicode.IsDigit(character)
	})
}

func newArtifactoryClients() ([]*artifactoryClient, error) {
	propertyGroupMetricName := strings.TrimSpace(os.Getenv("ARTIFACTORY_PROPERTY_GROUP_SIZE_METRIC_NAME"))
	if propertyGroupMetricName == "" {
		propertyGroupMetricName = "artifactory_property_group_size_bytes"
	}
	if !prometheusMetricNamePattern.MatchString(propertyGroupMetricName) {
		return nil, errors.New("ARTIFACTORY_PROPERTY_GROUP_SIZE_METRIC_NAME must be a valid prometheus metric name")
	}
	switch propertyGroupMetricName {
	case "artifactory_repository_size_missing_property_bytes",
		"artifactory_repository_special_size_bytes",
		"artifactory_up",
		"artifactory_scrape_timestamp_seconds":
		return nil, errors.New("ARTIFACTORY_PROPERTY_GROUP_SIZE_METRIC_NAME must not conflict with a built-in metric name")
	}
	propertyValueLabelName := strings.TrimSpace(os.Getenv("ARTIFACTORY_PROPERTY_VALUE_LABEL_NAME"))
	if propertyValueLabelName == "" {
		propertyValueLabelName = "property_value"
	}
	if !prometheusLabelNamePattern.MatchString(propertyValueLabelName) {
		return nil, errors.New("ARTIFACTORY_PROPERTY_VALUE_LABEL_NAME must be a valid prometheus label name")
	}
	if propertyValueLabelName == "server" {
		return nil, errors.New("ARTIFACTORY_PROPERTY_VALUE_LABEL_NAME must not be server")
	}

	var targets []artifactoryTargetConfig
	if configuredTargets := strings.TrimSpace(os.Getenv("ARTIFACTORY_TARGETS")); configuredTargets != "" {
		if err := json.Unmarshal([]byte(configuredTargets), &targets); err != nil {
			return nil, fmt.Errorf("ARTIFACTORY_TARGETS must be a json array: %w", err)
		}
		if len(targets) == 0 {
			return nil, errors.New("ARTIFACTORY_TARGETS must contain at least one target")
		}
	} else {
		return nil, errors.New("ARTIFACTORY_TARGETS is required")
	}

	clients := make([]*artifactoryClient, 0, len(targets))
	servers := make(map[string]struct{}, len(targets))
	for index, target := range targets {
		bitbucketBaseUrl := strings.TrimRight(strings.TrimSpace(target.BitbucketBaseUrl), "/")
		if bitbucketBaseUrl == "" {
			return nil, fmt.Errorf("artifactory target %d: bitbucketBaseUrl is required", index+1)
		}
		bitbucketGroupKey := strings.TrimSpace(target.BitbucketGroupKey)
		if bitbucketGroupKey == "" {
			return nil, fmt.Errorf("artifactory target %d: bitbucketGroupKey is required", index+1)
		}
		bitbucketProjectKey := strings.TrimSpace(target.BitbucketProjectKey)
		if bitbucketProjectKey == "" {
			return nil, fmt.Errorf("artifactory target %d: bitbucketProjectKey is required", index+1)
		}
		bitbucketRepositorySlug := strings.TrimSpace(target.BitbucketRepositorySlug)
		if bitbucketRepositorySlug == "" {
			return nil, fmt.Errorf("artifactory target %d: bitbucketRepositorySlug is required", index+1)
		}
		bitbucketCredentials, err := resolveTargetCredentials(index+1, "bitbucket", targetCredentials{
			token:       target.BitbucketToken,
			tokenEnv:    target.BitbucketTokenEnv,
			username:    target.BitbucketUsername,
			password:    target.BitbucketPassword,
			passwordEnv: target.BitbucketPasswordEnv,
		})
		if err != nil {
			return nil, err
		}
		baseUrl := strings.TrimRight(strings.TrimSpace(target.Url), "/")
		if baseUrl == "" {
			return nil, fmt.Errorf("artifactory target %d: url is required", index+1)
		}
		server := strings.TrimSpace(target.Server)
		if server == "" {
			server = baseUrl
		}
		if _, exists := servers[server]; exists {
			return nil, fmt.Errorf("artifactory target %d: server %q is duplicated", index+1, server)
		}
		servers[server] = struct{}{}
		credentials, err := resolveTargetCredentials(index+1, "", targetCredentials{
			token:       target.Token,
			tokenEnv:    target.TokenEnv,
			username:    target.Username,
			password:    target.Password,
			passwordEnv: target.PasswordEnv,
		})
		if err != nil {
			return nil, err
		}
		bitbucketCache := &bitbucketCache{}
		clients = append(clients, &artifactoryClient{
			baseUrl:                 baseUrl,
			server:                  server,
			bitbucketBaseUrl:        bitbucketBaseUrl,
			bitbucketGroupKey:       bitbucketGroupKey,
			bitbucketToken:          bitbucketCredentials.token,
			bitbucketUsername:       bitbucketCredentials.username,
			bitbucketPassword:       bitbucketCredentials.password,
			bitbucketProjectKey:     bitbucketProjectKey,
			bitbucketRepositorySlug: bitbucketRepositorySlug,
			propertyGroupMetricName: propertyGroupMetricName,
			propertyValueLabelName:  propertyValueLabelName,
			token:                   credentials.token,
			username:                credentials.username,
			password:                credentials.password,
			http:                    &http.Client{Timeout: 15 * time.Second},
			bitbucketCache:          bitbucketCache,
		})
	}
	return clients, nil
}

func resolveTargetCredentials(targetNumber int, prefix string, configured targetCredentials) (targetCredentials, error) {
	tokenField := credentialFieldName(prefix, "token")
	tokenEnvField := credentialFieldName(prefix, "tokenEnv")
	passwordField := credentialFieldName(prefix, "password")
	passwordEnvField := credentialFieldName(prefix, "passwordEnv")

	token, err := resolveCredentialValue(targetNumber, configured.token, configured.tokenEnv, tokenField, tokenEnvField)
	if err != nil {
		return targetCredentials{}, err
	}
	password, err := resolveCredentialValue(targetNumber, configured.password, configured.passwordEnv, passwordField, passwordEnvField)
	if err != nil {
		return targetCredentials{}, err
	}
	if (configured.username == "") != (password == "") {
		return targetCredentials{}, fmt.Errorf("artifactory target %d: %s and %s must be set together", targetNumber, credentialFieldName(prefix, "username"), passwordField)
	}
	return targetCredentials{
		token:    token,
		username: configured.username,
		password: password,
	}, nil
}

func credentialFieldName(prefix, field string) string {
	if prefix == "" {
		return field
	}
	return prefix + strings.ToUpper(field[:1]) + field[1:]
}

func resolveCredentialValue(targetNumber int, value, envName, valueField, envField string) (string, error) {
	envName = strings.TrimSpace(envName)
	if envName == "" {
		return value, nil
	}
	if value != "" {
		return "", fmt.Errorf("artifactory target %d: set either %s or %s, not both", targetNumber, valueField, envField)
	}
	resolved, exists := os.LookupEnv(envName)
	if !exists || resolved == "" {
		return "", fmt.Errorf("artifactory target %d: %s environment variable %q is unset or empty", targetNumber, valueField, envName)
	}
	return resolved, nil
}

func (c *artifactoryClient) setAuthentication(req *http.Request) {
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	} else if c.username != "" {
		req.SetBasicAuth(c.username, c.password)
	}
}

func (c *artifactoryClient) setBitbucketAuthentication(req *http.Request) {
	if c.bitbucketToken != "" {
		req.Header.Set("Authorization", "Bearer "+c.bitbucketToken)
	} else if c.bitbucketUsername != "" {
		req.SetBasicAuth(c.bitbucketUsername, c.bitbucketPassword)
	}
}

func (c *artifactoryClient) repositorySizes() ([]repositorySummary, error) {
	req, err := http.NewRequest(http.MethodGet, c.baseUrl+"/artifactory/api/storageinfo", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	c.setAuthentication(req)

	resp, err := c.doRequest(req, "artifactory")
	if err != nil {
		return nil, fmt.Errorf("request storage summary: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil, fmt.Errorf("storage summary returned http %s", resp.Status)
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read storage summary: %w", err)
	}
	var summary storageInfo
	if err := json.Unmarshal(body, &summary); err != nil {
		return nil, fmt.Errorf("decode storage summary: %w", err)
	}
	return summary.Repositories, nil
}

func (c *artifactoryClient) bitbucketGroupValue(repositoryKey string) ([]string, error) {
	var lastErr error
	for attempt := 1; attempt <= bitbucketFetchAttempts; attempt++ {
		value, err := c.bitbucketGroupValueAttempt(repositoryKey)
		if err == nil {
			return value, nil
		}
		lastErr = err
		if attempt < bitbucketFetchAttempts {
			slog.Warn("bitbucket repository fetch failed; retrying",
				"repository", repositoryKey,
				"attempt", attempt,
				"max_attempts", bitbucketFetchAttempts,
				"error", err)
			time.Sleep(bitbucketFetchRetryDelay)
		}
	}
	return nil, lastErr
}

func (c *artifactoryClient) bitbucketGroupValueAttempt(repositoryKey string) ([]string, error) {
	rawUrl := c.bitbucketRepositoryUrl("/raw/repos/" + url.PathEscape(repositoryKey) + ".yaml")
	req, err := http.NewRequest(http.MethodGet, rawUrl, nil)
	if err != nil {
		return nil, fmt.Errorf("create bitbucket request for repository %q: %w", repositoryKey, err)
	}
	req.Header.Set("Accept", "application/yaml, text/yaml, */*")
	c.setBitbucketAuthentication(req)

	resp, err := c.doRequest(req, "bitbucket")
	if err != nil {
		return nil, fmt.Errorf("request bitbucket data for repository %q: %w", repositoryKey, err)
	}
	if resp.StatusCode == http.StatusNotFound {
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		return nil, nil
	}
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		return nil, fmt.Errorf("bitbucket data for repository %q returned http %s", repositoryKey, resp.Status)
	}

	body, readErr := io.ReadAll(resp.Body)
	resp.Body.Close()
	if readErr != nil {
		return nil, fmt.Errorf("read bitbucket data for repository %q: %w", repositoryKey, readErr)
	}
	return parseBitbucketGroupValues(body, c.bitbucketGroupKey), nil
}

func (c *artifactoryClient) bitbucketLatestCommit() (string, string, error) {
	type branch struct {
		DisplayID    string `json:"displayId"`
		IsDefault    bool   `json:"isDefault"`
		LatestCommit string `json:"latestCommit"`
	}
	type branchPage struct {
		IsLastPage    bool     `json:"isLastPage"`
		NextPageStart int      `json:"nextPageStart"`
		Values        []branch `json:"values"`
	}

	start := 0
	for {
		branchesUrl, err := url.Parse(c.bitbucketRepositoryUrl("/branches"))
		if err != nil {
			return "", "", fmt.Errorf("parse bitbucket branches url: %w", err)
		}
		query := branchesUrl.Query()
		query.Set("start", fmt.Sprint(start))
		branchesUrl.RawQuery = query.Encode()
		req, err := http.NewRequest(http.MethodGet, branchesUrl.String(), nil)
		if err != nil {
			return "", "", fmt.Errorf("create bitbucket branches request: %w", err)
		}
		req.Header.Set("Accept", "application/json")
		c.setBitbucketAuthentication(req)

		resp, err := c.doRequest(req, "bitbucket")
		if err != nil {
			return "", "", fmt.Errorf("request bitbucket branches: %w", err)
		}
		if resp.StatusCode != http.StatusOK {
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			return "", "", fmt.Errorf("bitbucket branches returned http %s", resp.Status)
		}
		var page branchPage
		decodeErr := json.NewDecoder(resp.Body).Decode(&page)
		resp.Body.Close()
		if decodeErr != nil {
			return "", "", fmt.Errorf("decode bitbucket branches: %w", decodeErr)
		}
		for _, candidate := range page.Values {
			if candidate.IsDefault {
				if candidate.DisplayID == "" {
					return "", "", errors.New("default bitbucket branch has an empty displayId")
				}
				if candidate.LatestCommit == "" {
					return "", "", errors.New("default bitbucket branch has an empty latestCommit")
				}
				return candidate.DisplayID, candidate.LatestCommit, nil
			}
		}
		if page.IsLastPage {
			return "", "", errors.New("bitbucket response has no default branch")
		}
		if page.NextPageStart <= start {
			return "", "", errors.New("bitbucket branch pagination did not advance")
		}
		start = page.NextPageStart
	}
}

func (c *artifactoryClient) bitbucketRepositoryUrl(path string) string {
	return c.bitbucketBaseUrl + "/rest/api/latest/projects/" + url.PathEscape(c.bitbucketProjectKey) +
		"/repos/" + url.PathEscape(c.bitbucketRepositorySlug) + path
}

type timedResponseBody struct {
	io.ReadCloser
	logCompletion func(error)
	once          sync.Once
}

func (body *timedResponseBody) Read(data []byte) (int, error) {
	count, err := body.ReadCloser.Read(data)
	if err != nil {
		if err == io.EOF {
			body.finish(nil)
		} else {
			body.finish(err)
		}
	}
	return count, err
}

func (body *timedResponseBody) Close() error {
	err := body.ReadCloser.Close()
	body.finish(err)
	return err
}

func (body *timedResponseBody) finish(err error) {
	body.once.Do(func() { body.logCompletion(err) })
}

func (c *artifactoryClient) doRequest(req *http.Request, service string) (*http.Response, error) {
	switch service {
	case "artifactory":
		outgoingArtifactoryRequestsTotal.Add(1)
	case "bitbucket":
		outgoingBitbucketRequestsTotal.Add(1)
	}
	started := time.Now()
	resp, err := c.http.Do(req)
	if err != nil || resp == nil || resp.Body == nil {
		c.logOutboundRequest(req, service, started, resp, err)
		return resp, err
	}
	resp.Body = &timedResponseBody{
		ReadCloser: resp.Body,
		logCompletion: func(bodyErr error) {
			c.logOutboundRequest(req, service, started, resp, bodyErr)
		},
	}
	return resp, nil
}

func (c *artifactoryClient) logOutboundRequest(req *http.Request, service string, started time.Time, resp *http.Response, err error) {
	status := ""
	if resp != nil {
		status = resp.Status
	}
	errorMessage := ""
	if err != nil {
		errorMessage = err.Error()
	}
	attrs := []any{
		"service", service,
		"target", c.server,
		"method", req.Method,
		"host", req.URL.Host,
		"path", req.URL.Path,
		"duration", time.Since(started).String(),
		"status", status,
		"error", errorMessage,
	}
	if err != nil || resp == nil || resp.StatusCode >= http.StatusBadRequest {
		slog.Error("outbound_http_request failed", attrs...)
		return
	}
	slog.Debug("outbound_http_request", attrs...)
}

func (c *artifactoryClient) fetchBitbucketValues(repositories []repositorySummary) (map[string][]string, uint64, error) {
	started := time.Now()
	valuesByRepository := make(map[string][]string, len(repositories))
	var fetches atomic.Uint64
	type fetchResult struct {
		repository string
		values     []string
		err        error
	}

	slog.Info("retrieving bitbucket values for repositories")
	var succeeded atomic.Uint64
	var failed atomic.Uint64
	jobs := make(chan repositorySummary)
	results := make(chan fetchResult)
	stop := make(chan struct{})
	var workers sync.WaitGroup

	for range bitbucketFetchConcurrency {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for {
				select {
				case <-stop:
					return
				case repository, ok := <-jobs:
					if !ok {
						return
					}
					fetches.Add(1)
					values, err := c.bitbucketGroupValue(repository.Key)
					result := fetchResult{repository: repository.Key, values: values, err: err}
					select {
					case results <- result:
					case <-stop:
						return
					}
				}
			}
		}()
	}

	go func() {
		defer close(jobs)
		for _, repository := range repositories {
			if repository.Type == "NA" {
				continue
			}
			select {
			case jobs <- repository:
			case <-stop:
				return
			}
		}
	}()

	go func() {
		workers.Wait()
		close(results)
	}()

	var firstErr error
	completed := uint64(0)
	for result := range results {
		if result.err != nil {
			failed.Add(1)
			if firstErr == nil {
				firstErr = result.err
				close(stop)
			}
			continue
		}
		valuesByRepository[result.repository] = result.values
		succeeded.Add(1)
		completed++
		if completed%100 == 0 {
			slog.Info("bitbucket repository fetch progress", "completed", completed)
		}
	}

	if firstErr != nil {
		slog.Error("bitbucket repository fetch batch failed",
			"duration", time.Since(started).String(),
			"attempted", fetches.Load(),
			"succeeded", succeeded.Load(),
			"failed", failed.Load())
		return nil, fetches.Load(), firstErr
	}
	slog.Info("bitbucket repository fetch batch completed",
		"duration", time.Since(started).String(),
		"attempted", fetches.Load(),
		"succeeded", succeeded.Load(),
		"failed", failed.Load())
	return valuesByRepository, fetches.Load(), nil
}

func (c *artifactoryClient) initializeBitbucketCache() error {
	defaultBranch, latestCommit, err := c.bitbucketLatestCommit()
	if err != nil {
		return err
	}
	repositories, err := c.repositorySizes()
	if err != nil {
		return err
	}
	values, fetches, err := c.fetchBitbucketValues(repositories)
	if err != nil {
		return err
	}
	cache := c.bitbucketCache
	cache.mu.Lock()
	cache.defaultBranch = defaultBranch
	cache.latestCommit = latestCommit
	cache.values = values
	cache.stats.repositoriesSeen += uint64(len(repositories))
	cache.stats.repositoriesEligible += countEligibleRepositories(repositories)
	cache.stats.ungroupedRepositories += countUngroupedRepositories(repositories, values)
	cache.stats.commitChecks++
	cache.stats.refreshes++
	cache.stats.bitbucketFetches += fetches
	cache.mu.Unlock()
	return nil
}

func (c *artifactoryClient) refreshBitbucketCache(latestCommit string) (bool, error) {
	cache := c.bitbucketCache
	cache.refreshMu.Lock()
	defer cache.refreshMu.Unlock()

	cache.mu.Lock()
	if cache.latestCommit == latestCommit {
		cache.mu.Unlock()
		return false, nil
	}
	cache.mu.Unlock()

	repositories, err := c.repositorySizes()
	if err != nil {
		cache.mu.Lock()
		cache.stats.errors++
		cache.mu.Unlock()
		return false, err
	}
	values, fetches, err := c.fetchBitbucketValues(repositories)
	if err != nil {
		cache.mu.Lock()
		cache.stats.errors++
		cache.stats.bitbucketFetches += fetches
		cache.mu.Unlock()
		return false, err
	}

	cache.mu.Lock()
	cache.latestCommit = latestCommit
	cache.values = values
	cache.stats.repositoriesSeen += uint64(len(repositories))
	cache.stats.repositoriesEligible += countEligibleRepositories(repositories)
	cache.stats.ungroupedRepositories += countUngroupedRepositories(repositories, values)
	cache.stats.commitChecks++
	cache.stats.refreshes++
	cache.stats.bitbucketFetches += fetches
	cache.mu.Unlock()
	return true, nil
}

func (c *artifactoryClient) bitbucketGroupValues(repositories []repositorySummary) map[string][]string {
	valuesByRepository := make(map[string][]string, len(repositories))
	cache := c.bitbucketCache
	cache.mu.Lock()
	defer cache.mu.Unlock()
	cache.stats.repositoriesSeen += uint64(len(repositories))
	cache.stats.repositoriesEligible += countEligibleRepositories(repositories)
	for _, repository := range repositories {
		if repository.Type == "NA" {
			continue
		}
		values, exists := cache.values[repository.Key]
		if exists {
			cache.stats.hits++
		} else {
			cache.stats.misses++
		}
		if len(values) == 0 {
			cache.stats.ungroupedRepositories++
			continue
		}
		valuesByRepository[repository.Key] = values
	}
	return valuesByRepository
}

func requestLoggingHandler(next http.Handler, clients []*artifactoryClient) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		incomingRequestsTotal.Add(1)
		started := time.Now()
		defer func() {
			var totals bitbucketCacheStats
			cacheTargets := 0
			for _, client := range clients {
				if client.bitbucketCache == nil {
					continue
				}
				client.bitbucketCache.mu.Lock()
				cacheTargets++
				totals.repositoriesSeen += client.bitbucketCache.stats.repositoriesSeen
				totals.repositoriesEligible += client.bitbucketCache.stats.repositoriesEligible
				totals.ungroupedRepositories += client.bitbucketCache.stats.ungroupedRepositories
				totals.commitChecks += client.bitbucketCache.stats.commitChecks
				totals.hits += client.bitbucketCache.stats.hits
				totals.misses += client.bitbucketCache.stats.misses
				totals.refreshes += client.bitbucketCache.stats.refreshes
				totals.bitbucketFetches += client.bitbucketCache.stats.bitbucketFetches
				totals.errors += client.bitbucketCache.stats.errors
				client.bitbucketCache.mu.Unlock()
			}
			slog.Info("http request",
				"method", r.Method,
				"path", r.URL.Path,
				"remote", r.RemoteAddr,
				"duration", time.Since(started).String(),
				"bitbucket_cache_targets", fmt.Sprintf("%d/%d", cacheTargets, len(clients)),
				"repositories_seen_total", totals.repositoriesSeen,
				"repositories_eligible_total", totals.repositoriesEligible,
				"repositories_ungrouped_total", totals.ungroupedRepositories,
				"bitbucket_commit_checks_total", totals.commitChecks,
				"bitbucket_cache_hits_total", totals.hits,
				"bitbucket_cache_misses_total", totals.misses,
				"bitbucket_cache_refreshes_total", totals.refreshes,
				"bitbucket_fetches_total", totals.bitbucketFetches,
				"bitbucket_cache_errors_total", totals.errors)
		}()
		next.ServeHTTP(w, r)
	})
}

func handleMetrics(w http.ResponseWriter, r *http.Request, clients []*artifactoryClient) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", http.MethodGet+", "+http.MethodHead)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	metricName := "artifactory_property_group_size_bytes"
	propertyValueLabelName := "property_value"
	if len(clients) > 0 && clients[0].propertyGroupMetricName != "" {
		metricName = clients[0].propertyGroupMetricName
	}
	if len(clients) > 0 && clients[0].propertyValueLabelName != "" {
		propertyValueLabelName = clients[0].propertyValueLabelName
	}
	families := []metricFamily{
		{name: metricName, help: "Repository storage grouped by a value from Bitbucket yaml, in bytes."},
		{name: "artifactory_repository_size_missing_property_bytes", help: "Total storage used by repositories without the configured Bitbucket group value, in bytes."},
		{name: "artifactory_repository_special_size_bytes", help: "Storage used by an Artifactory storage-summary entry with repoType NA, in bytes."},
		{name: "artifactory_up", help: "Whether the most recent Artifactory storage request succeeded."},
		{name: "artifactory_scrape_timestamp_seconds", help: "Unix timestamp of the most recent Artifactory storage summary request."},
	}
	familyIndex := make(map[string]int, len(families))
	for i := range families {
		familyIndex[families[i].name] = i
	}
	addSample := func(name string, labels []metricLabel, value float64) {
		index := familyIndex[name]
		families[index].samples = append(families[index].samples, formatMetricSample(name, labels, value))
	}

	for _, client := range clients {
		now := time.Now()
		repositories, err := client.repositorySizes()
		var groupValuesByRepository map[string][]string
		if err == nil {
			groupValuesByRepository = client.bitbucketGroupValues(repositories)
		}
		up := 1.0
		if err != nil {
			up = 0
			slog.Error("artifactory scrape failed", "server", client.server, "error", err)
		}
		addSample("artifactory_up", []metricLabel{{name: "server", value: client.server}}, up)
		addSample("artifactory_scrape_timestamp_seconds", []metricLabel{{name: "server", value: client.server}}, float64(now.Unix()))
		if err != nil {
			continue
		}

		groupSizes := make(map[string]float64)
		missingPropertySize := 0.0
		specialRepositorySizes := make(map[string]float64)
		for _, repository := range repositories {
			sizeBytes, err := repository.UsedSpaceInBytes.Int64()
			if err != nil || sizeBytes < 0 {
				slog.Error("skipping repository with invalid usedSpaceInBytes",
					"repository", repository.Key,
					"server", client.server,
					"value", repository.UsedSpaceInBytes)
				continue
			}
			size := float64(sizeBytes)
			if repository.Type == "NA" {
				specialRepositorySizes[repository.Key] = size
				continue
			}
			values := groupValuesByRepository[repository.Key]
			if len(values) == 0 {
				missingPropertySize += size
				continue
			}
			for _, value := range values {
				groupSizes[value] += size
			}
		}
		specialRepositoryKeys := make([]string, 0, len(specialRepositorySizes))
		for repositoryKey := range specialRepositorySizes {
			specialRepositoryKeys = append(specialRepositoryKeys, repositoryKey)
		}
		sort.Strings(specialRepositoryKeys)
		for _, repositoryKey := range specialRepositoryKeys {
			addSample("artifactory_repository_special_size_bytes", []metricLabel{
				{name: "server", value: client.server},
				{name: "repoKey", value: repositoryKey},
			}, specialRepositorySizes[repositoryKey])
		}

		groupValues := make([]string, 0, len(groupSizes))
		for value := range groupSizes {
			groupValues = append(groupValues, value)
		}
		sort.Strings(groupValues)
		for _, value := range groupValues {
			addSample(metricName, []metricLabel{
				{name: "server", value: client.server},
				{name: propertyValueLabelName, value: value},
			}, groupSizes[value])
		}
		addSample("artifactory_repository_size_missing_property_bytes", []metricLabel{{name: "server", value: client.server}}, missingPropertySize)
	}

	var output strings.Builder
	for _, family := range families {
		if len(family.samples) == 0 {
			continue
		}
		fmt.Fprintf(&output, "# HELP %s %s\n# TYPE %s gauge\n", family.name, escapeMetricHelp(family.help), family.name)
		for _, sample := range family.samples {
			output.WriteString(sample)
		}
	}

	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	if r.Method != http.MethodHead {
		_, _ = io.WriteString(w, output.String())
	}
}

func formatMetricSample(name string, labels []metricLabel, value float64) string {
	var sample strings.Builder
	sample.WriteString(name)
	if len(labels) > 0 {
		sample.WriteByte('{')
		for i, label := range labels {
			if i > 0 {
				sample.WriteByte(',')
			}
			fmt.Fprintf(&sample, `%s="%s"`, label.name, escapeMetricLabelValue(label.value))
		}
		sample.WriteByte('}')
	}
	sample.WriteByte(' ')
	sample.WriteString(strconv.FormatFloat(value, 'g', -1, 64))
	sample.WriteByte('\n')
	return sample.String()
}

func escapeMetricHelp(value string) string {
	return strings.NewReplacer(`\`, `\\`, "\n", `\n`).Replace(value)
}

func escapeMetricLabelValue(value string) string {
	return strings.NewReplacer(`\`, `\\`, "\n", `\n`, `"`, `\"`).Replace(value)
}
