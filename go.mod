module github.com/jtarchie/steps

go 1.27.4

require (
	github.com/Masterminds/semver/v3 v3.5.0
	github.com/achetronic/adk-utils-go v1.5.0
	github.com/alecthomas/chroma/v3 v3.1.1
	github.com/alecthomas/kong v1.17.0
	github.com/aws/aws-sdk-go-v2 v1.51.4
	github.com/aws/aws-sdk-go-v2/config v1.34.5
	github.com/aws/aws-sdk-go-v2/service/ec2 v1.358.2
	github.com/aws/aws-sdk-go-v2/service/ssm v1.86.5
	github.com/aws/smithy-go v1.33.1
	github.com/chromedp/cdproto v0.161.1
	github.com/chromedp/chromedp v0.24.3
	github.com/containerd/errdefs v1.0.0
	github.com/digitalocean/godo v1.250.0
	github.com/distribution/reference v0.6.0
	github.com/dlclark/regexp2/v2 v2.19.0
	github.com/dop251/goja v0.0.0-20261230123208-ecee7c350258
	github.com/expr-lang/expr v1.18.2
	github.com/fergusstrange/embedded-postgres v1.34.0
	github.com/frioux/leatherman v0.0.0-20261221130341-2f07150df124
	github.com/go-task/slim-sprig/v3 v3.0.0
	github.com/google/go-containerregistry v0.22.1
	github.com/google/uuid v1.6.0
	github.com/gorilla/websocket v1.5.4-0.20240701034025-d67f41855da4
	github.com/jackc/pgx/v5 v5.14.1
	github.com/jtarchie/terminal-to-html/v3 v3.0.0-20261115153356-f51bceb5a400
	github.com/kevinburke/ssh_config v1.6.0
	github.com/klauspost/compress v1.21.0
	github.com/labstack/echo-otel/v5 v5.0.0
	github.com/labstack/echo/v5 v5.5.0
	github.com/landlock-lsm/go-landlock v0.11.2
	github.com/lmittmann/tint v1.2.1
	github.com/markbates/goth v1.82.0
	github.com/moby/moby/api v1.57.1
	github.com/moby/moby/client v0.6.4
	github.com/modelcontextprotocol/go-sdk v1.9.1
	github.com/robfig/cron/v3 v3.0.1
	github.com/santhosh-tekuri/jsonschema/v6 v6.0.3
	github.com/yuin/goldmark/v2 v2.2.1
	go.opentelemetry.io/contrib/bridges/otelslog v0.21.1
	go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp v0.73.0
	go.opentelemetry.io/otel v1.48.0
	go.opentelemetry.io/otel/exporters/otlp/otlplog/otlploghttp v0.24.0
	go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetrichttp v1.48.0
	go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp v1.48.0
	go.opentelemetry.io/otel/metric v1.48.0
	go.opentelemetry.io/otel/sdk v1.48.0
	go.opentelemetry.io/otel/sdk/log v1.48.0
	go.opentelemetry.io/otel/sdk/metric v1.48.0
	go.opentelemetry.io/otel/trace v1.48.0
	go.opentelemetry.io/proto/otlp v1.12.0
	go.uber.org/goleak v1.3.0
	go.yaml.in/yaml/v4 v4.0.0
	golang.org/x/crypto v0.62.0
	golang.org/x/oauth2 v0.38.0
	golang.org/x/sys v0.51.0
	golang.org/x/text v0.45.0
	golang.org/x/tools v0.54.0
	golang.zx2c4.com/wireguard v0.0.0-20261024220952-b3bc704ef0ee
	google.golang.org/adk/v2 v2.11.0
	google.golang.org/api v0.319.0
	google.golang.org/genai v1.85.0
	google.golang.org/protobuf v1.36.12
	modernc.org/sqlite v1.64.0
)

require (
	cloud.google.com/go v0.123.0 // indirect
	cloud.google.com/go/auth v0.24.8 // indirect
	cloud.google.com/go/auth/oauth2adapt v0.3.1 // indirect
	cloud.google.com/go/compute/metadata v0.10.0 // indirect
	github.com/Microsoft/go-winio v0.6.4 // indirect
	github.com/aws/aws-sdk-go-v2/credentials v1.22.5 // indirect
	github.com/aws/aws-sdk-go-v2/feature/ec2/imds v1.20.19 // indirect
	github.com/aws/aws-sdk-go-v2/internal/configsources v1.5.22 // indirect
	github.com/aws/aws-sdk-go-v2/internal/endpoints/v2 v2.8.22 // indirect
	github.com/aws/aws-sdk-go-v2/internal/v4a v1.5.22 // indirect
	github.com/aws/aws-sdk-go-v2/service/internal/accept-encoding v1.13.34 // indirect
	github.com/aws/aws-sdk-go-v2/service/internal/presigned-url v1.14.22 // indirect
	github.com/aws/aws-sdk-go-v2/service/signin v1.16.5 // indirect
	github.com/aws/aws-sdk-go-v2/service/sso v1.41.5 // indirect
	github.com/aws/aws-sdk-go-v2/service/ssooidc v1.46.5 // indirect
	github.com/aws/aws-sdk-go-v2/service/sts v1.57.5 // indirect
	github.com/cenkalti/backoff/v7 v7.1.5 // indirect
	github.com/cespare/xxhash/v2 v2.3.0 // indirect
	github.com/containerd/errdefs/pkg v0.3.0 // indirect
	github.com/dlclark/regexp2 v1.12.0 // indirect
	github.com/docker/cli v29.10.2+incompatible // indirect
	github.com/docker/docker-credential-helpers v0.9.14 // indirect
	github.com/docker/go-connections v0.8.2 // indirect
	github.com/docker/go-units v0.5.0 // indirect
	github.com/dustin/go-humanize v1.1.0 // indirect
	github.com/felixge/httpsnoop v1.1.0 // indirect
	github.com/go-json-experiment/json v1.27.2 // indirect
	github.com/go-logr/logr v1.4.4 // indirect
	github.com/go-logr/stdr v1.2.2 // indirect
	github.com/go-sourcemap/sourcemap v2.1.4+incompatible // indirect
	github.com/google/btree v1.1.3 // indirect
	github.com/google/go-cmp v0.7.0 // indirect
	github.com/google/go-querystring v1.2.0 // indirect
	github.com/google/jsonschema-go v0.4.4 // indirect
	github.com/google/pprof v0.0.0-20261229172543-bc282936bd86 // indirect
	github.com/google/s2a-go v0.1.11 // indirect
	github.com/googleapis/enterprise-certificate-proxy v0.3.26 // indirect
	github.com/googleapis/gax-go/v2 v2.27.1 // indirect
	github.com/grpc-ecosystem/grpc-gateway/v2 v2.35.0 // indirect
	github.com/hashicorp/go-cleanhttp v0.5.2 // indirect
	github.com/hashicorp/go-retryablehttp v0.7.8 // indirect
	github.com/jackc/pgpassfile v1.0.0 // indirect
	github.com/jackc/pgservicefile v0.0.0-20240606120523-5a60cdf6a761 // indirect
	github.com/jackc/puddle/v2 v2.2.4 // indirect
	github.com/lib/pq v1.12.3 // indirect
	github.com/mattn/go-isatty v0.0.24 // indirect
	github.com/moby/docker-image-spec v1.3.1 // indirect
	github.com/ncruces/go-strftime v1.3.0 // indirect
	github.com/opencontainers/go-digest v1.0.0 // indirect
	github.com/opencontainers/image-spec v1.1.1 // indirect
	github.com/remyoudompheng/bigfft v0.0.0-20230129092748-24d4a6f8daec // indirect
	github.com/segmentio/asm v1.2.1 // indirect
	github.com/segmentio/encoding v0.5.4 // indirect
	github.com/sirupsen/logrus v1.10.2 // indirect
	github.com/xi2/xz v0.0.0-20171230120015-48954b6210f8 // indirect
	github.com/yosida95/uritemplate/v3 v3.0.2 // indirect
	go.opentelemetry.io/auto/sdk v1.2.2 // indirect
	go.opentelemetry.io/otel/exporters/otlp/otlptrace v1.48.0 // indirect
	go.opentelemetry.io/otel/log v1.48.0 // indirect
	go.opentelemetry.io/proto/slim/otlp v1.12.0 // indirect
	golang.org/x/mod v0.44.0 // indirect
	golang.org/x/net v0.65.0 // indirect
	golang.org/x/sync v0.25.0 // indirect
	golang.org/x/time v0.16.0 // indirect
	golang.zx2c4.com/wintun v0.0.0-20230126152724-0fa3db229ce2 // indirect
	google.golang.org/genproto/googleapis/api v0.0.0-20261221170044-6871568f69e5 // indirect
	google.golang.org/genproto/googleapis/rpc v0.0.0-20261221170044-6871568f69e5 // indirect
	google.golang.org/grpc v1.86.0 // indirect
	gvisor.dev/gvisor v0.0.0-20250503011706-39ed1f5ac29c // indirect
	kernel.org/pub/linux/libs/security/libcap/psx v1.2.78 // indirect
	modernc.org/libc v1.83.6 // indirect
	modernc.org/mathutil v1.7.1 // indirect
	modernc.org/memory v1.13.2 // indirect
)
