module github.com/rossoctl/context-guru

go 1.26.4

// Bifrost provides the provider-agnostic message/request schema our components operate on,
// plus the proxy engine the context-guru-proxy binary embeds.
require github.com/maximhq/bifrost/core v1.7.0

// accountant prices context operations. The proxy and the dashboard import it, and the tests import its shared test cases.
require github.com/rossoctl/accountant v0.18.1-0.20261203094237-6f0bad26ef9d

require (
	github.com/alexaandru/go-sitter-forest/c v1.9.4
	github.com/alexaandru/go-sitter-forest/c_sharp v1.9.6
	github.com/alexaandru/go-sitter-forest/cpp v1.9.5
	github.com/alexaandru/go-sitter-forest/go v1.9.4
	github.com/alexaandru/go-sitter-forest/java v1.9.5
	github.com/alexaandru/go-sitter-forest/javascript v1.9.2
	github.com/alexaandru/go-sitter-forest/kotlin v1.9.4
	github.com/alexaandru/go-sitter-forest/php v1.9.5
	github.com/alexaandru/go-sitter-forest/python v1.9.10
	github.com/alexaandru/go-sitter-forest/ruby v1.9.3
	github.com/alexaandru/go-sitter-forest/rust v1.9.13
	github.com/alexaandru/go-sitter-forest/scala v1.9.8
	github.com/alexaandru/go-sitter-forest/swift v1.9.5
	github.com/alexaandru/go-sitter-forest/tsx v1.9.2
	github.com/alexaandru/go-sitter-forest/typescript v1.9.4
	github.com/tidwall/gjson v1.18.0
	github.com/tidwall/sjson v1.2.5
	github.com/tiktoken-go/tokenizer v0.7.0
	github.com/tree-sitter/go-tree-sitter v0.25.0
	go.opentelemetry.io/otel v1.47.0
	go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp v1.47.0
	go.opentelemetry.io/otel/sdk v1.47.0
	go.opentelemetry.io/otel/trace v1.47.0
	go.starlark.net v0.0.0-20260708150628-5395d018f003
	golang.org/x/crypto v0.58.0
	golang.org/x/sync v0.24.0
	gopkg.in/yaml.v3 v3.0.1
	modernc.org/sqlite v1.56.0
)

require (
	github.com/rossoctl/accountant/events v0.18.1-0.20261203094237-6f0bad26ef9d
	github.com/rossoctl/accountant/host v0.18.1-0.20261203094237-6f0bad26ef9d
	github.com/rossoctl/accountant/metrics v0.18.1-0.20261203094237-6f0bad26ef9d
	go.opentelemetry.io/otel/sdk/log v1.47.0
)

require (
	github.com/andybalholm/brotli v1.2.2 // indirect
	github.com/bahlo/generic-list-go v0.2.0 // indirect
	github.com/buger/jsonparser v1.1.2 // indirect
	github.com/bytedance/gopkg v0.1.3 // indirect
	github.com/bytedance/sonic v1.15.1 // indirect
	github.com/bytedance/sonic/loader v0.5.1 // indirect
	github.com/cenkalti/backoff/v5 v5.0.3 // indirect
	github.com/cespare/xxhash/v2 v2.3.0 // indirect
	github.com/cloudwego/base64x v0.1.6 // indirect
	github.com/dlclark/regexp2 v1.11.5 // indirect
	github.com/dustin/go-humanize v1.0.1 // indirect
	github.com/go-logr/logr v1.4.4 // indirect
	github.com/go-logr/stdr v1.2.2 // indirect
	github.com/google/uuid v1.6.0 // indirect
	github.com/grpc-ecosystem/grpc-gateway/v2 v2.31.0 // indirect
	github.com/invopop/jsonschema v0.13.0 // indirect
	github.com/klauspost/compress v1.18.7 // indirect
	github.com/klauspost/cpuid/v2 v2.3.0 // indirect
	github.com/mailru/easyjson v0.9.1 // indirect
	github.com/mark3labs/mcp-go v0.43.2 // indirect
	github.com/mattn/go-isatty v0.0.24 // indirect
	github.com/mattn/go-pointer v0.0.1 // indirect
	github.com/ncruces/go-strftime v1.0.0 // indirect
	github.com/remyoudompheng/bigfft v0.0.0-20230129092748-24d4a6f8daec // indirect
	github.com/spf13/cast v1.10.0 // indirect
	github.com/tidwall/match v1.1.1 // indirect
	github.com/tidwall/pretty v1.3.0 // indirect
	github.com/twitchyliquid64/golang-asm v0.15.1 // indirect
	github.com/valyala/bytebufferpool v1.0.0 // indirect
	github.com/valyala/fasthttp v1.71.0 // indirect
	github.com/wk8/go-ordered-map/v2 v2.1.8 // indirect
	github.com/yosida95/uritemplate/v3 v3.0.2 // indirect
	go.opentelemetry.io/auto/sdk v1.2.1 // indirect
	go.opentelemetry.io/otel/exporters/otlp/otlptrace v1.47.0 // indirect
	go.opentelemetry.io/otel/log v1.47.0 // indirect
	go.opentelemetry.io/otel/metric v1.47.0
	go.opentelemetry.io/otel/sdk/metric v1.47.0
	go.opentelemetry.io/proto/otlp v1.11.1 // indirect
	golang.org/x/arch v0.23.0 // indirect
	golang.org/x/net v0.62.0 // indirect
	golang.org/x/sys v0.49.0 // indirect
	golang.org/x/text v0.43.0 // indirect
	google.golang.org/genproto/googleapis/api v0.0.0-20260928230214-8a89bd6388cc // indirect
	google.golang.org/genproto/googleapis/rpc v0.0.0-20260928230214-8a89bd6388cc // indirect
	google.golang.org/grpc v1.84.0 // indirect
	google.golang.org/protobuf v1.36.12 // indirect
	modernc.org/libc v1.74.4 // indirect
	modernc.org/mathutil v1.7.1 // indirect
	modernc.org/memory v1.11.0 // indirect
)
