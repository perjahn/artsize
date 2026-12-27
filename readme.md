# Artifactory repository size exporter

A small Prometheus exporter that reads repository sizes from Artifactory and groups
them by values in corresponding Bitbucket-hosted yaml files.

## Configure and run

### Environment variables

| Variable | Required | Description |
| --- | --- | --- |
| `ARTIFACTORY_TARGETS` | Yes | Json array of Artifactory/Bitbucket targets. |
| `BITBUCKET_WEBHOOK_USERNAME` | Yes | Basic-auth username accepted by `/bitbucket/webhook`. |
| `BITBUCKET_WEBHOOK_PASSWORD` | Yes | Basic-auth password accepted by `/bitbucket/webhook`. |
| `ARTIFACTORY_PROPERTY_GROUP_SIZE_METRIC_NAME` | No | Name of the grouped repository-size metric. Default is `artifactory_property_group_size_bytes` |
| `ARTIFACTORY_PROPERTY_VALUE_LABEL_NAME` | No | Label name used for the configured Bitbucket property value. Default is `property_value` |
| `LISTEN_ADDR` | No | Http listen address. Default is `:9657` |

Example `ARTIFACTORY_TARGETS` value with two targets:

```json
[
  {
    "url": "https://artifactory-one.example.com",
    "server": "production",
    "tokenEnv": "ARTIFACTORY_TOKEN_PRODUCTION",
    "bitbucketBaseUrl": "https://bitbucket.example.com",
    "bitbucketGroupKey": "team",
    "bitbucketProjectKey": "PROJECTONE",
    "bitbucketRepositorySlug": "repo-config-one",
    "bitbucketTokenEnv": "BITBUCKET_TOKEN"
  },
  {
    "url": "https://artifactory-two.example.com",
    "server": "staging",
    "username": "artifactory-user",
    "password": "artifactory-password",
    "bitbucketBaseUrl": "https://bitbucket.example.com",
    "bitbucketGroupKey": "owner",
    "bitbucketProjectKey": "PROJECTTWO",
    "bitbucketRepositorySlug": "repo-config-two",
    "bitbucketUsername": "bitbucket-user",
    "bitbucketPassword": "bitbucket-password"
  }
]
```

Configure all targets in the required `ARTIFACTORY_TARGETS` json array. Each
target requires `url`, `bitbucketBaseUrl`, `bitbucketGroupKey`,
`bitbucketProjectKey`, and `bitbucketRepositorySlug`.

In `ARTIFACTORY_TARGETS`, target credentials can either be supplied directly
through the `username`, `password`/`token`, and `bitbucketUsername`,
`bitbucketPassword`/`bitbucketToken` fields, or if desired, be configured as
using additional environment variables instead, i.e. by using `passwordEnv`,
`tokenEnv`, `bitbucketPasswordEnv` and  `bitbucketTokenEnv`. This is
particulary useful when hosting in a Kubernetes environment and having
sensitive values stored as Secrets.

Target `url` values should not include a trailing `/artifactory` path.
Every metric includes a `server` label, it's intended to have a short name
to aggregate on; it defaults to that target's url. Server labels must be
unique per target.
 `bitbucketBaseUrl` is the Bitbucket server base url.
 `bitbucketGroupKey` names the field whose scalar value groups repository
 sizes. It must be a top-level field in every yaml file.

Set `ARTIFACTORY_PROPERTY_GROUP_SIZE_METRIC_NAME` to change the grouped-size
metric name. If unset or blank, it defaults to
`artifactory_property_group_size_bytes`. Set
`ARTIFACTORY_PROPERTY_VALUE_LABEL_NAME` to change the grouped metric's property
label name. If unset or blank, it defaults to `property_value`.

The webhook endpoint requires http basic auth. Set
`BITBUCKET_WEBHOOK_USERNAME` and `BITBUCKET_WEBHOOK_PASSWORD` in the service
environment; the process will not start if either is missing.

At startup, the service populates a cache that includes all fields from all
yaml files in Bitbucket. The cache is only updated on later webhook calls from
Bitbucket, i.e. not triggered by Prometheus scraping.
The yaml files in Bitbucket is read from the default branch. And the repo's
`latestCommit` is used as the cache version.
In the case the Bitbucket repo has been updated, the service fetches the yaml
grouping value for every Artifactory repository and holds those values in
memory.
It constructs the url to each yaml file by uding `bitbucketBaseUrl`, the
project key, the repository slug, and the key of the Artifactory repository:

- `GET /rest/api/latest/projects/{projectKey}/repos/{repositorySlug}/raw/repos/{artifactoryRepo}.yaml`

Configure the Bitbucket webhook to POST to `/bitbucket/webhook`. A cache is
refreshed only when `repository.slug` and `repository.project.key` match a
target's `bitbucketRepositorySlug` and `bitbucketProjectKey`, and a `changes`
entry matches that repository's default branch with `ref.type` equal to
`BRANCH` and a non-empty `toHash`. The `toHash` becomes the cached
`latestCommit`; repeated hashes are ignored. A refresh reloads that target's
yaml values and replaces the cache only after all requests succeed. Failed
refreshes retain the prior cache.

The service listens on `:9657` by default; set `LISTEN_ADDR` to change it.
Prometheus metrics are served at `/metrics`, and `/healthz` is a process health
check. Artifactory repository sizes are refreshed on each Prometheus scrape.
Bitbucket group values are loaded at startup and refreshed only by matching
default-branch webhooks. Each target's Bitbucket credentials are used for its
yaml and latest-commit requests.

## Endpoints

| Endpoint | Method | Authentication | Description |
| --- | --- | --- | --- |
| `/metrics` | `GET`, `HEAD` | None | Returns Prometheus metrics. Each scrape refreshes Artifactory repository sizes and reads Bitbucket grouping values from the cache. |
| `/bitbucket/webhook` | `POST` | Http basic auth using `BITBUCKET_WEBHOOK_USERNAME` and `BITBUCKET_WEBHOOK_PASSWORD` | Accepts a Bitbucket repository change payload. Matching default-branch changes refresh the target's cached yaml values. |
| `/healthz` | `GET` | None | Returns process health; successful responses have status `200` and body `ok`. |

Each incoming http request is logged with its duration and cumulative
repository/cache counters, including repositories seen, eligible and
ungrouped, cache hits/misses/refreshes, Bitbucket fetches and errors. Outbound
http latency logs include time through response-body consumption or close.

## Metrics

Missing files (http 404), keys, or values are counted as ungrouped.
Other request failures and invalid yaml fail startup or a cache refresh.

- `artifactory_property_group_size_bytes{property_value}`: total storage for
  repositories whose Bitbucket yaml has the configured grouping key and value.
  The metric and label names remain configurable for compatibility. A
  repository contributes its size to one group.
- `artifactory_repository_size_missing_property_bytes`: total storage for
  repositories whose Bitbucket yaml is missing, has no configured key, or has
  an empty value. Their sizes are excluded from groups and added together in
  this single metric; missing Bitbucket values are not logged as an error.
- `artifactory_repository_special_size_bytes{repoKey}`: storage for each
  Artifactory storage-summary entry whose `repoType` is `NA`. This includes
  special entries such as `TOTAL`, `auto-trashcan`, and `jfrog-support-bundle`;
  `TOTAL` is an aggregate and should not be added to the other entries.
- `artifactory_up`: 1 when the most recent Artifactory request succeeded,
  otherwise 0.
- `artifactory_scrape_timestamp_seconds`: Unix time of the most recent api
  request.

For example, a successful scrape from the `production` server could return:

```text
artifactory_property_group_size_bytes{server="production",property_value="blue"} 1048576
artifactory_property_group_size_bytes{server="production",property_value="green"} 2097152
artifactory_repository_size_missing_property_bytes{server="production"} 512000
artifactory_repository_special_size_bytes{server="production",repoKey="TOTAL"} 3849728
artifactory_repository_special_size_bytes{server="production",repoKey="auto-trashcan"} 128000
artifactory_repository_special_size_bytes{server="production",repoKey="jfrog-support-bundle"} 64000
artifactory_up{server="production"} 1
artifactory_scrape_timestamp_seconds{server="production"} 1760000000
```

Repository sizes use Artifactory's numeric `usedSpaceInBytes` field directly,
with no unit conversion. Repositories with an invalid or negative byte count
are skipped and logged.
