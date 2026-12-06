# Third-party notices

Wardyn is Apache-2.0. This file lists the third-party components distributed
with it and the licences they are distributed under. Verbatim licence texts are
in `licenses/texts/` (`licenses/` under `/usr/share/doc/wardyn/` in the images and `/usr/local/wardyn/share/doc/` in the macOS runner package). Regenerate with `make notices ARGS=fix`; CI fails on drift.

The licence cell is go-licenses' single-id classification of each module's LICENSE file; where a module is distributed under more than one licence, licenses/texts/ carries the authoritative verbatim text.

## Go modules (compiled into the shipped binaries)

Scope: reachable from `./cmd/...` under the production build tags `docker,k8s`, and from `./cmd/wardyn-macvm` built for darwin/arm64 with cgo (the macOS VM helper).

| module | licence | source |
|---|---|---|
| `filippo.io/age` | BSD-3-Clause | https://github.com/FiloSottile/age/blob/v1.4.0/LICENSE |
| `filippo.io/edwards25519` | BSD-3-Clause | https://github.com/FiloSottile/edwards25519/blob/v1.2.0/LICENSE |
| `filippo.io/hpke` | BSD-3-Clause | https://github.com/FiloSottile/hpke/blob/v0.4.0/LICENSE |
| `github.com/Code-Hex/go-infinity-channel` | MIT | https://github.com/Code-Hex/go-infinity-channel/blob/v1.0.0/LICENSE |
| `github.com/Code-Hex/vz/v3` | MIT | https://github.com/Code-Hex/vz/blob/v3.8.0/LICENSE |
| `github.com/agnivade/levenshtein` | MIT | https://github.com/agnivade/levenshtein/blob/v1.2.2/License.txt |
| `github.com/asaskevich/govalidator` | MIT | https://github.com/asaskevich/govalidator/blob/a9d515a09cc2/LICENSE |
| `github.com/aws/aws-sdk-go-v2` | Apache-2.0 | https://github.com/aws/aws-sdk-go-v2/blob/v1.49.0/LICENSE.txt |
| `github.com/aws/aws-sdk-go-v2/config` | Apache-2.0 | https://github.com/aws/aws-sdk-go-v2/blob/config/v1.33.26/config/LICENSE.txt |
| `github.com/aws/aws-sdk-go-v2/credentials` | Apache-2.0 | https://github.com/aws/aws-sdk-go-v2/blob/credentials/v1.21.7/credentials/LICENSE.txt |
| `github.com/aws/aws-sdk-go-v2/feature/ec2/imds` | Apache-2.0 | https://github.com/aws/aws-sdk-go-v2/blob/feature/ec2/imds/v1.20.12/feature/ec2/imds/LICENSE.txt |
| `github.com/aws/aws-sdk-go-v2/internal/configsources` | Apache-2.0 | https://github.com/aws/aws-sdk-go-v2/blob/internal/configsources/v1.5.15/internal/configsources/LICENSE.txt |
| `github.com/aws/aws-sdk-go-v2/internal/endpoints/v2` | Apache-2.0 | https://github.com/aws/aws-sdk-go-v2/blob/internal/endpoints/v2.8.15/internal/endpoints/v2/LICENSE.txt |
| `github.com/aws/aws-sdk-go-v2/internal/sync/singleflight` | BSD-3-Clause | https://github.com/aws/aws-sdk-go-v2/blob/v1.49.0/internal/sync/singleflight/LICENSE |
| `github.com/aws/aws-sdk-go-v2/internal/v4a` | Apache-2.0 | https://github.com/aws/aws-sdk-go-v2/blob/internal/v4a/v1.5.15/internal/v4a/LICENSE.txt |
| `github.com/aws/aws-sdk-go-v2/service/internal/accept-encoding` | Apache-2.0 | https://github.com/aws/aws-sdk-go-v2/blob/service/internal/accept-encoding/v1.13.27/service/internal/accept-encoding/LICENSE.txt |
| `github.com/aws/aws-sdk-go-v2/service/internal/presigned-url` | Apache-2.0 | https://github.com/aws/aws-sdk-go-v2/blob/service/internal/presigned-url/v1.14.15/service/internal/presigned-url/LICENSE.txt |
| `github.com/aws/aws-sdk-go-v2/service/kms` | Apache-2.0 | https://github.com/aws/aws-sdk-go-v2/blob/service/kms/v1.63.3/service/kms/LICENSE.txt |
| `github.com/aws/aws-sdk-go-v2/service/signin` | Apache-2.0 | https://github.com/aws/aws-sdk-go-v2/blob/service/signin/v1.14.3/service/signin/LICENSE.txt |
| `github.com/aws/aws-sdk-go-v2/service/sso` | Apache-2.0 | https://github.com/aws/aws-sdk-go-v2/blob/service/sso/v1.39.8/service/sso/LICENSE.txt |
| `github.com/aws/aws-sdk-go-v2/service/ssooidc` | Apache-2.0 | https://github.com/aws/aws-sdk-go-v2/blob/service/ssooidc/v1.44.8/service/ssooidc/LICENSE.txt |
| `github.com/aws/aws-sdk-go-v2/service/sts` | Apache-2.0 | https://github.com/aws/aws-sdk-go-v2/blob/service/sts/v1.54.0/service/sts/LICENSE.txt |
| `github.com/aws/smithy-go` | Apache-2.0 | https://github.com/aws/smithy-go/blob/v1.28.11/LICENSE |
| `github.com/aws/smithy-go/internal/sync/singleflight` | BSD-3-Clause | https://github.com/aws/smithy-go/blob/v1.28.11/internal/sync/singleflight/LICENSE |
| `github.com/aws/smithy-go/transport/http/protocol/internal/json/internal/stdlib` | BSD-3-Clause | https://github.com/aws/smithy-go/blob/v1.28.11/transport/http/protocol/internal/json/internal/stdlib/LICENSE |
| `github.com/bradleyfalzon/ghinstallation/v2` | Apache-2.0 | https://github.com/bradleyfalzon/ghinstallation/blob/v2.19.0/LICENSE |
| `github.com/cenkalti/backoff/v5` | MIT | https://github.com/cenkalti/backoff/blob/v5.0.3/LICENSE |
| `github.com/cespare/xxhash/v2` | MIT | https://github.com/cespare/xxhash/blob/v2.3.0/LICENSE.txt |
| `github.com/coder/websocket` | ISC | https://github.com/coder/websocket/blob/v1.8.15/LICENSE.txt |
| `github.com/containerd/errdefs` | Apache-2.0 | https://github.com/containerd/errdefs/blob/v1.0.0/LICENSE |
| `github.com/containerd/errdefs/pkg` | Apache-2.0 | https://github.com/containerd/errdefs/blob/pkg/v0.3.0/pkg/LICENSE |
| `github.com/coreos/go-oidc/v3/oidc` | Apache-2.0 | https://github.com/coreos/go-oidc/blob/v3.21.0/LICENSE |
| `github.com/cyberphone/json-canonicalization/go/src/webpki.org/jsoncanonicalizer` | Apache-2.0 | https://github.com/cyberphone/json-canonicalization/blob/19d51d7fe467/LICENSE |
| `github.com/davecgh/go-spew/spew` | ISC | https://github.com/davecgh/go-spew/blob/d8f796af33cc/LICENSE |
| `github.com/digitorus/pkcs7` | MIT | https://github.com/digitorus/pkcs7/blob/05f79448fa77/LICENSE |
| `github.com/digitorus/timestamp` | BSD-2-Clause | https://github.com/digitorus/timestamp/blob/220c5c2851b7/LICENSE |
| `github.com/distribution/reference` | Apache-2.0 | https://github.com/distribution/reference/blob/v0.6.0/LICENSE |
| `github.com/docker/go-connections` | Apache-2.0 | https://github.com/docker/go-connections/blob/v0.8.2/LICENSE |
| `github.com/docker/go-units` | Apache-2.0 | https://github.com/docker/go-units/blob/v0.5.0/LICENSE |
| `github.com/emicklei/go-restful/v3` | MIT | https://github.com/emicklei/go-restful/blob/v3.13.0/LICENSE |
| `github.com/felixge/httpsnoop` | MIT | https://github.com/felixge/httpsnoop/blob/v1.1.0/LICENSE.txt |
| `github.com/fxamacker/cbor/v2` | MIT | https://github.com/fxamacker/cbor/blob/v2.9.1/LICENSE |
| `github.com/go-chi/chi/v5` | MIT | https://github.com/go-chi/chi/blob/v5.5.0/LICENSE |
| `github.com/go-jose/go-jose/v4` | Apache-2.0 | https://github.com/go-jose/go-jose/blob/v4.1.9/LICENSE |
| `github.com/go-jose/go-jose/v4/json` | BSD-3-Clause | https://github.com/go-jose/go-jose/blob/v4.1.9/json/LICENSE |
| `github.com/go-logr/logr` | Apache-2.0 | https://github.com/go-logr/logr/blob/v1.4.4/LICENSE |
| `github.com/go-logr/stdr` | Apache-2.0 | https://github.com/go-logr/stdr/blob/v1.2.2/LICENSE |
| `github.com/go-openapi/analysis` | Apache-2.0 | https://github.com/go-openapi/analysis/blob/v1.0.1/LICENSE |
| `github.com/go-openapi/errors` | Apache-2.0 | https://github.com/go-openapi/errors/blob/v0.22.9/LICENSE |
| `github.com/go-openapi/jsonpointer` | Apache-2.0 | https://github.com/go-openapi/jsonpointer/blob/v1.0.2/LICENSE |
| `github.com/go-openapi/jsonreference` | Apache-2.0 | https://github.com/go-openapi/jsonreference/blob/v1.0.3/LICENSE |
| `github.com/go-openapi/loads` | Apache-2.0 | https://github.com/go-openapi/loads/blob/v0.25.3/LICENSE |
| `github.com/go-openapi/runtime` | Apache-2.0 | https://github.com/go-openapi/runtime/blob/v0.33.4/LICENSE |
| `github.com/go-openapi/runtime/middleware/denco` | MIT | https://github.com/go-openapi/runtime/blob/v0.33.4/middleware/denco/LICENSE |
| `github.com/go-openapi/runtime/server-middleware` | Apache-2.0 | https://github.com/go-openapi/runtime/blob/server-middleware/v0.33.4/server-middleware/LICENSE |
| `github.com/go-openapi/spec` | Apache-2.0 | https://github.com/go-openapi/spec/blob/v1.0.1/LICENSE |
| `github.com/go-openapi/strfmt` | Apache-2.0 | https://github.com/go-openapi/strfmt/blob/v0.27.4/LICENSE |
| `github.com/go-openapi/swag` | Apache-2.0 | https://github.com/go-openapi/swag/blob/v0.29.2/LICENSE |
| `github.com/go-openapi/swag/cmdutils` | Apache-2.0 | https://github.com/go-openapi/swag/blob/cmdutils/v0.29.2/cmdutils/LICENSE |
| `github.com/go-openapi/swag/conv` | Apache-2.0 | https://github.com/go-openapi/swag/blob/conv/v0.29.2/conv/LICENSE |
| `github.com/go-openapi/swag/fileutils` | Apache-2.0 | https://github.com/go-openapi/swag/blob/fileutils/v0.29.2/fileutils/LICENSE |
| `github.com/go-openapi/swag/jsonutils` | Apache-2.0 | https://github.com/go-openapi/swag/blob/jsonutils/v0.29.2/jsonutils/LICENSE |
| `github.com/go-openapi/swag/loading` | Apache-2.0 | https://github.com/go-openapi/swag/blob/loading/v0.29.2/loading/LICENSE |
| `github.com/go-openapi/swag/mangling` | Apache-2.0 | https://github.com/go-openapi/swag/blob/mangling/v0.29.2/mangling/LICENSE |
| `github.com/go-openapi/swag/netutils` | Apache-2.0 | https://github.com/go-openapi/swag/blob/netutils/v0.29.2/netutils/LICENSE |
| `github.com/go-openapi/swag/pools` | Apache-2.0 | https://github.com/go-openapi/swag/blob/pools/v0.29.2/pools/LICENSE |
| `github.com/go-openapi/swag/stringutils` | Apache-2.0 | https://github.com/go-openapi/swag/blob/stringutils/v0.29.2/stringutils/LICENSE |
| `github.com/go-openapi/swag/typeutils` | Apache-2.0 | https://github.com/go-openapi/swag/blob/typeutils/v0.29.2/typeutils/LICENSE |
| `github.com/go-openapi/swag/yamlutils` | Apache-2.0 | https://github.com/go-openapi/swag/blob/yamlutils/v0.29.2/yamlutils/LICENSE |
| `github.com/go-openapi/validate` | Apache-2.0 | https://github.com/go-openapi/validate/blob/v1.0.1/LICENSE |
| `github.com/go-viper/mapstructure/v2` | MIT | https://github.com/go-viper/mapstructure/blob/v2.5.0/LICENSE |
| `github.com/gobwas/glob` | MIT | https://github.com/gobwas/glob/blob/v1.1.0/LICENSE |
| `github.com/godbus/dbus/v5` | BSD-2-Clause | https://github.com/godbus/dbus/blob/v5.2.4/LICENSE |
| `github.com/golang-jwt/jwt/v4` | MIT | https://github.com/golang-jwt/jwt/blob/v4.5.2/LICENSE |
| `github.com/google/btree` | Apache-2.0 | https://github.com/google/btree/blob/v1.1.3/LICENSE |
| `github.com/google/certificate-transparency-go` | Apache-2.0 | https://github.com/google/certificate-transparency-go/blob/v1.4.0/LICENSE |
| `github.com/google/gnostic-models` | Apache-2.0 | https://github.com/google/gnostic-models/blob/v0.7.0/LICENSE |
| `github.com/google/go-containerregistry/pkg/name` | Apache-2.0 | https://github.com/google/go-containerregistry/blob/v0.22.1/LICENSE |
| `github.com/google/go-github/v88/github` | BSD-3-Clause | https://github.com/google/go-github/blob/v88.0.0/LICENSE |
| `github.com/google/go-querystring/query` | BSD-3-Clause | https://github.com/google/go-querystring/blob/v1.2.0/LICENSE |
| `github.com/google/uuid` | BSD-3-Clause | https://github.com/google/uuid/blob/v1.6.0/LICENSE |
| `github.com/gorilla/websocket` | BSD-2-Clause | https://github.com/gorilla/websocket/blob/e064f32e3674/LICENSE |
| `github.com/grpc-ecosystem/grpc-gateway/v2` | BSD-3-Clause | https://github.com/grpc-ecosystem/grpc-gateway/blob/v2.33.0/LICENSE |
| `github.com/in-toto/attestation/go/v1` | Apache-2.0 | https://github.com/in-toto/attestation/blob/v1.2.0/LICENSE |
| `github.com/in-toto/in-toto-golang/in_toto` | Apache-2.0 | https://github.com/in-toto/in-toto-golang/blob/v0.11.0/LICENSE |
| `github.com/jackc/pgpassfile` | MIT | https://github.com/jackc/pgpassfile/blob/v1.0.0/LICENSE |
| `github.com/jackc/pgservicefile` | MIT | https://github.com/jackc/pgservicefile/blob/5a60cdf6a761/LICENSE |
| `github.com/jackc/pgx/v5` | MIT | https://github.com/jackc/pgx/blob/v5.13.0/LICENSE |
| `github.com/jackc/puddle/v2` | MIT | https://github.com/jackc/puddle/blob/v2.2.3/LICENSE |
| `github.com/jezek/xgb` | BSD-3-Clause | https://github.com/jezek/xgb/blob/v1.3.1/LICENSE |
| `github.com/json-iterator/go` | MIT | https://github.com/json-iterator/go/blob/v1.1.12/LICENSE |
| `github.com/kr/fs` | BSD-3-Clause | https://github.com/kr/fs/blob/v0.1.0/LICENSE |
| `github.com/lestrrat-go/blackmagic` | MIT | https://github.com/lestrrat-go/blackmagic/blob/v1.0.4/LICENSE |
| `github.com/lestrrat-go/dsig` | MIT | https://github.com/lestrrat-go/dsig/blob/v1.4.0/LICENSE |
| `github.com/lestrrat-go/httpcc` | MIT | https://github.com/lestrrat-go/httpcc/blob/v1.0.1/LICENSE |
| `github.com/lestrrat-go/httprc/v3` | MIT | https://github.com/lestrrat-go/httprc/blob/v3.0.6/LICENSE |
| `github.com/lestrrat-go/jwx/v3` | MIT | https://github.com/lestrrat-go/jwx/blob/v3.4.0/LICENSE |
| `github.com/lestrrat-go/option/v2` | MIT | https://github.com/lestrrat-go/option/blob/v2.0.0/LICENSE |
| `github.com/moby/docker-image-spec/specs-go/v1` | Apache-2.0 | https://github.com/moby/docker-image-spec/blob/v1.3.1/LICENSE |
| `github.com/moby/moby/api` | Apache-2.0 | https://github.com/moby/moby/blob/api/v1.57.0/api/LICENSE |
| `github.com/moby/moby/client` | Apache-2.0 | https://github.com/moby/moby/blob/client/v0.6.3/client/LICENSE |
| `github.com/moby/spdystream` | Apache-2.0 | https://github.com/moby/spdystream/blob/v0.5.1/LICENSE |
| `github.com/moby/spdystream/spdy` | BSD-3-Clause | https://github.com/moby/spdystream/blob/v0.5.1/spdy/LICENSE |
| `github.com/modern-go/concurrent` | Apache-2.0 | https://github.com/modern-go/concurrent/blob/bacd9c7ef1dd/LICENSE |
| `github.com/modern-go/reflect2` | Apache-2.0 | https://github.com/modern-go/reflect2/blob/35a7c28c31ee/LICENSE |
| `github.com/munnerz/goautoneg` | BSD-3-Clause | https://github.com/munnerz/goautoneg/blob/a7dc8b61c822/LICENSE |
| `github.com/oklog/ulid/v2` | Apache-2.0 | https://github.com/oklog/ulid/blob/v2.1.2/LICENSE |
| `github.com/open-policy-agent/opa` | Apache-2.0 | https://github.com/open-policy-agent/opa/blob/v1.23.0/LICENSE |
| `github.com/open-policy-agent/opa/internal/edittree/bitvector` | BSD-3-Clause | https://github.com/open-policy-agent/opa/blob/v1.23.0/internal/edittree/bitvector/license.txt |
| `github.com/open-policy-agent/opa/internal/gojsonschema` | Apache-2.0 | https://github.com/open-policy-agent/opa/blob/v1.23.0/internal/gojsonschema/LICENSE-APACHE-2.0.txt |
| `github.com/open-policy-agent/opa/internal/methodlesstemplate` | BSD-3-Clause | https://github.com/open-policy-agent/opa/blob/v1.23.0/internal/methodlesstemplate/LICENSE |
| `github.com/open-policy-agent/opa/internal/semver` | Apache-2.0 | https://github.com/open-policy-agent/opa/blob/v1.23.0/internal/semver/LICENSE |
| `github.com/opencontainers/go-digest` | Apache-2.0 | https://github.com/opencontainers/go-digest/blob/v1.0.0/LICENSE |
| `github.com/opencontainers/image-spec/specs-go` | Apache-2.0 | https://github.com/opencontainers/image-spec/blob/v1.1.1/LICENSE |
| `github.com/pkg/errors` | BSD-2-Clause | https://github.com/pkg/errors/blob/v0.9.1/LICENSE |
| `github.com/pkg/sftp` | BSD-2-Clause | https://github.com/pkg/sftp/blob/v1.13.13/LICENSE |
| `github.com/pmezard/go-difflib/difflib` | BSD-3-Clause | https://github.com/pmezard/go-difflib/blob/5d4384ee4fb2/LICENSE |
| `github.com/secure-systems-lab/go-securesystemslib` | MIT | https://github.com/secure-systems-lab/go-securesystemslib/blob/v0.11.1/LICENSE |
| `github.com/shibumi/go-pathspec` | Apache-2.0 | https://github.com/shibumi/go-pathspec/blob/v1.3.0/LICENSE |
| `github.com/sigstore/protobuf-specs/gen/pb-go` | Apache-2.0 | https://github.com/sigstore/protobuf-specs/blob/a84bc5ff572a/LICENSE |
| `github.com/sigstore/rekor-tiles/v2` | Apache-2.0 | https://github.com/sigstore/rekor-tiles/blob/v2.4.2/LICENSE |
| `github.com/sigstore/rekor/pkg` | Apache-2.0 | https://github.com/sigstore/rekor/blob/v1.6.5/LICENSE |
| `github.com/sigstore/sigstore-go` | Apache-2.0 | https://github.com/sigstore/sigstore-go/blob/v1.4.1/LICENSE |
| `github.com/sigstore/sigstore/pkg` | Apache-2.0 | https://github.com/sigstore/sigstore/blob/v1.11.4/LICENSE |
| `github.com/sigstore/timestamp-authority/v2/pkg` | Apache-2.0 | https://github.com/sigstore/timestamp-authority/blob/v2.2.0/LICENSE |
| `github.com/sirupsen/logrus` | MIT | https://github.com/sirupsen/logrus/blob/v1.10.2/LICENSE |
| `github.com/spf13/cobra` | Apache-2.0 | https://github.com/spf13/cobra/blob/v1.10.2/LICENSE.txt |
| `github.com/spf13/pflag` | BSD-3-Clause | https://github.com/spf13/pflag/blob/v1.1.0/LICENSE |
| `github.com/spiffe/go-spiffe/v2` | Apache-2.0 | https://github.com/spiffe/go-spiffe/blob/v2.10.0/LICENSE |
| `github.com/spiffe/spire-api-sdk/proto/spire/api` | Apache-2.0 | https://github.com/spiffe/spire-api-sdk/blob/v1.16.0/LICENSE |
| `github.com/theupdateframework/go-tuf/v2/metadata` | Apache-2.0 | https://github.com/theupdateframework/go-tuf/blob/v2.4.2/LICENSE |
| `github.com/transparency-dev/formats/log` | Apache-2.0 | https://github.com/transparency-dev/formats/blob/v0.1.1/LICENSE |
| `github.com/transparency-dev/merkle` | Apache-2.0 | https://github.com/transparency-dev/merkle/blob/v0.0.2/LICENSE |
| `github.com/valyala/fastjson` | MIT | https://github.com/valyala/fastjson/blob/v1.6.10/LICENSE |
| `github.com/vektah/gqlparser/v2` | MIT | https://github.com/vektah/gqlparser/blob/v2.5.64/LICENSE |
| `github.com/x448/float16` | MIT | https://github.com/x448/float16/blob/v0.8.4/LICENSE |
| `github.com/xeipuuv/gojsonpointer` | Apache-2.0 | https://github.com/xeipuuv/gojsonpointer/blob/02993c407bfb/LICENSE-APACHE-2.0.txt |
| `github.com/xeipuuv/gojsonreference` | Apache-2.0 | https://github.com/xeipuuv/gojsonreference/blob/bd5ef7bd5415/LICENSE-APACHE-2.0.txt |
| `github.com/yashtewari/glob-intersection` | Apache-2.0 | https://github.com/yashtewari/glob-intersection/blob/v0.2.0/LICENSE |
| `github.com/youmark/pkcs8` | MIT | https://github.com/youmark/pkcs8/blob/a2c0da244d78/LICENSE |
| `github.com/zalando/go-keyring` | MIT | https://github.com/zalando/go-keyring/blob/v0.2.8/LICENSE |
| `go.opentelemetry.io/auto/sdk` | Apache-2.0 | https://github.com/open-telemetry/opentelemetry-go-instrumentation/blob/sdk/v1.2.1/sdk/LICENSE |
| `go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp` | Apache-2.0 | https://github.com/open-telemetry/opentelemetry-go-contrib/blob/instrumentation/net/http/otelhttp/v0.72.0/instrumentation/net/http/otelhttp/LICENSE |
| `go.opentelemetry.io/otel` | Apache-2.0 | https://github.com/open-telemetry/opentelemetry-go/blob/v1.47.0/LICENSE |
| `go.opentelemetry.io/otel/log` | Apache-2.0 | https://github.com/open-telemetry/opentelemetry-go/blob/log/v1.47.0/log/LICENSE |
| `go.opentelemetry.io/otel/metric` | Apache-2.0 | https://github.com/open-telemetry/opentelemetry-go/blob/metric/v1.47.0/metric/LICENSE |
| `go.opentelemetry.io/otel/trace` | Apache-2.0 | https://github.com/open-telemetry/opentelemetry-go/blob/trace/v1.47.0/trace/LICENSE |
| `go.opentelemetry.io/proto/otlp` | Apache-2.0 | https://github.com/open-telemetry/opentelemetry-proto-go/blob/otlp/v1.11.1/otlp/LICENSE |
| `go.yaml.in/yaml/v2` | Apache-2.0 | https://github.com/yaml/go-yaml/blob/v2.4.4/LICENSE |
| `go.yaml.in/yaml/v3` | MIT | https://github.com/yaml/go-yaml/blob/v3.0.6/LICENSE |
| `golang.org/x/crypto` | BSD-3-Clause | https://cs.opensource.google/go/x/crypto/+/v0.59.0:LICENSE |
| `golang.org/x/exp/constraints` | BSD-3-Clause | https://cs.opensource.google/go/x/exp/+/f0251eb4:LICENSE |
| `golang.org/x/mod` | BSD-3-Clause | https://cs.opensource.google/go/x/mod/+/v0.43.0:LICENSE |
| `golang.org/x/net` | BSD-3-Clause | https://cs.opensource.google/go/x/net/+/v0.63.0:LICENSE |
| `golang.org/x/oauth2` | BSD-3-Clause | https://cs.opensource.google/go/x/oauth2/+/v0.38.0:LICENSE |
| `golang.org/x/sync` | BSD-3-Clause | https://cs.opensource.google/go/x/sync/+/v0.25.0:LICENSE |
| `golang.org/x/sys` | BSD-3-Clause | https://cs.opensource.google/go/x/sys/+/v0.50.0:LICENSE |
| `golang.org/x/term` | BSD-3-Clause | https://cs.opensource.google/go/x/term/+/v0.48.0:LICENSE |
| `golang.org/x/text` | BSD-3-Clause | https://cs.opensource.google/go/x/text/+/v0.44.0:LICENSE |
| `golang.org/x/time/rate` | BSD-3-Clause | https://cs.opensource.google/go/x/time/+/v0.16.0:LICENSE |
| `google.golang.org/genproto/googleapis/api` | Apache-2.0 | https://github.com/googleapis/go-genproto/blob/2ffab32bce7e/googleapis/api/LICENSE |
| `google.golang.org/genproto/googleapis/rpc/status` | Apache-2.0 | https://github.com/googleapis/go-genproto/blob/ce908d29299b/googleapis/rpc/LICENSE |
| `google.golang.org/grpc` | Apache-2.0 | https://github.com/grpc/grpc-go/blob/v1.85.0/LICENSE |
| `google.golang.org/protobuf` | BSD-3-Clause | https://github.com/protocolbuffers/protobuf-go/blob/v1.36.12/LICENSE |
| `gopkg.in/evanphx/json-patch.v4` | BSD-3-Clause | https://github.com/evanphx/json-patch/blob/v4.13.0/LICENSE |
| `gopkg.in/inf.v0` | BSD-3-Clause | https://github.com/go-inf/inf/blob/v0.9.1/LICENSE |
| `gopkg.in/yaml.v3` | MIT | https://github.com/go-yaml/yaml/blob/v3.0.1/LICENSE |
| `gvisor.dev/gvisor/pkg` | Apache-2.0 | https://github.com/gvisor/gvisor/blob/9680d69bf798/LICENSE |
| `k8s.io/api` | Apache-2.0 | https://github.com/kubernetes/api/blob/v0.37.3/LICENSE |
| `k8s.io/apimachinery/pkg` | Apache-2.0 | https://github.com/kubernetes/apimachinery/blob/v0.37.3/LICENSE |
| `k8s.io/apimachinery/third_party/forked/golang` | BSD-3-Clause | https://github.com/kubernetes/apimachinery/blob/v0.37.3/third_party/forked/golang/LICENSE |
| `k8s.io/client-go` | Apache-2.0 | https://github.com/kubernetes/client-go/blob/v0.37.3/LICENSE |
| `k8s.io/klog/v2` | Apache-2.0 | https://github.com/kubernetes/klog/blob/v2.140.0/LICENSE |
| `k8s.io/kube-openapi/pkg` | Apache-2.0 | https://github.com/kubernetes/kube-openapi/blob/d427ff9ee9ad/LICENSE |
| `k8s.io/kube-openapi/pkg/internal/third_party/go-json-experiment/json` | BSD-3-Clause | https://github.com/kubernetes/kube-openapi/blob/d427ff9ee9ad/pkg/internal/third_party/go-json-experiment/json/LICENSE |
| `k8s.io/kube-openapi/pkg/validation/spec` | Apache-2.0 | https://github.com/kubernetes/kube-openapi/blob/d427ff9ee9ad/pkg/validation/spec/LICENSE |
| `k8s.io/streaming/pkg` | Apache-2.0 | https://github.com/kubernetes/streaming/blob/v0.37.3/LICENSE |
| `k8s.io/utils` | Apache-2.0 | https://github.com/kubernetes/utils/blob/be93311217bd/LICENSE |
| `k8s.io/utils/internal/third_party/forked/golang/net` | BSD-3-Clause | https://github.com/kubernetes/utils/blob/be93311217bd/internal/third_party/forked/golang/LICENSE |
| `sigs.k8s.io/json` | Apache-2.0 | https://github.com/kubernetes-sigs/json/blob/2d320260d730/LICENSE |
| `sigs.k8s.io/randfill` | Apache-2.0 | https://github.com/kubernetes-sigs/randfill/blob/v1.0.0/LICENSE |
| `sigs.k8s.io/structured-merge-diff/v6` | Apache-2.0 | https://github.com/kubernetes-sigs/structured-merge-diff/blob/v6.4.2/LICENSE |
| `sigs.k8s.io/yaml` | Apache-2.0 | https://github.com/kubernetes-sigs/yaml/blob/v1.6.0/LICENSE |

## UI packages (bundled into the console shipped inside wardynd)

| package | version | licence |
|---|---|---|
| `@babel/runtime` | 7.29.7, 7.29.10 | MIT |
| `@floating-ui/core` | 1.8.0 | MIT |
| `@floating-ui/dom` | 1.8.0 | MIT |
| `@floating-ui/react-dom` | 2.1.9 | MIT |
| `@floating-ui/utils` | 0.2.12 | MIT |
| `@fontsource/inter` | 5.3.0 | OFL-1.1 |
| `@fontsource/jetbrains-mono` | 5.3.0 | OFL-1.1 |
| `@novnc/novnc` | 1.7.0 | MPL-2.0 |
| `@radix-ui/number` | 1.1.3 | MIT |
| `@radix-ui/primitive` | 1.2.0 | MIT |
| `@radix-ui/react-alert-dialog` | 1.2.1 | MIT |
| `@radix-ui/react-arrow` | 1.1.17 | MIT |
| `@radix-ui/react-checkbox` | 1.4.1 | MIT |
| `@radix-ui/react-collection` | 1.2.0 | MIT |
| `@radix-ui/react-compose-refs` | 1.1.3, 1.1.5 | MIT |
| `@radix-ui/react-context` | 1.3.0 | MIT |
| `@radix-ui/react-dialog` | 1.3.1 | MIT |
| `@radix-ui/react-direction` | 1.2.0 | MIT |
| `@radix-ui/react-dismissable-layer` | 1.2.1 | MIT |
| `@radix-ui/react-dropdown-menu` | 2.2.1 | MIT |
| `@radix-ui/react-focus-guards` | 1.2.0 | MIT |
| `@radix-ui/react-focus-scope` | 1.3.1 | MIT |
| `@radix-ui/react-id` | 1.1.2, 1.1.4 | MIT |
| `@radix-ui/react-label` | 2.1.17 | MIT |
| `@radix-ui/react-menu` | 2.2.1 | MIT |
| `@radix-ui/react-popover` | 1.3.1 | MIT |
| `@radix-ui/react-popper` | 1.4.0 | MIT |
| `@radix-ui/react-portal` | 1.2.0 | MIT |
| `@radix-ui/react-presence` | 1.1.11 | MIT |
| `@radix-ui/react-primitive` | 2.1.6, 2.2.0 | MIT |
| `@radix-ui/react-radio-group` | 1.5.1 | MIT |
| `@radix-ui/react-roving-focus` | 1.2.1 | MIT |
| `@radix-ui/react-select` | 2.4.1 | MIT |
| `@radix-ui/react-slot` | 1.3.0, 1.5.0 | MIT |
| `@radix-ui/react-tabs` | 1.2.1 | MIT |
| `@radix-ui/react-use-callback-ref` | 1.1.5 | MIT |
| `@radix-ui/react-use-controllable-state` | 1.3.0 | MIT |
| `@radix-ui/react-use-effect-event` | 0.0.5 | MIT |
| `@radix-ui/react-use-is-hydrated` | 0.1.3 | MIT |
| `@radix-ui/react-use-layout-effect` | 1.1.2, 1.1.4 | MIT |
| `@radix-ui/react-use-rect` | 1.1.4 | MIT |
| `@radix-ui/react-use-size` | 1.1.5 | MIT |
| `@radix-ui/react-visually-hidden` | 1.2.13 | MIT |
| `@radix-ui/rect` | 1.1.3 | MIT |
| `@react-three/fiber` | 9.8.2 | MIT |
| `@solid-primitives/refs` | 1.1.3 | MIT |
| `@solid-primitives/transition-group` | 1.1.2 | MIT |
| `@solid-primitives/utils` | 6.4.0 | MIT |
| `@tanstack/query-core` | 5.107.1 | MIT |
| `@tanstack/react-query` | 5.107.1 | MIT |
| `@types/react` | 19.3.0 | MIT |
| `@types/react-dom` | 19.3.0 | MIT |
| `@types/react-reconciler` | 0.28.9 | MIT |
| `@types/webxr` | 0.5.24 | MIT |
| `@xterm/addon-clipboard` | 0.2.0 | MIT |
| `@xterm/addon-fit` | 0.11.0 | MIT |
| `@xterm/addon-unicode11` | 0.9.0 | MIT |
| `@xterm/addon-web-links` | 0.12.0 | MIT |
| `@xterm/addon-webgl` | 0.19.0 | MIT |
| `@xterm/xterm` | 6.0.0 | MIT |
| `aria-hidden` | 1.2.6 | MIT |
| `asciinema-player` | 3.17.0 | Apache-2.0 |
| `base64-js` | 1.5.1 | MIT |
| `buffer` | 6.0.3 | MIT |
| `camera-controls` | 3.1.2 | MIT |
| `class-variance-authority` | 0.7.1 | Apache-2.0 |
| `clsx` | 2.1.1 | MIT |
| `cmdk` | 1.1.1 | MIT |
| `cookie` | 1.1.1 | MIT |
| `csstype` | 3.2.3 | MIT |
| `detect-node-es` | 1.1.0 | MIT |
| `fast-equals` | 4.0.3 | MIT |
| `get-nonce` | 1.0.1 | MIT |
| `ieee754` | 1.2.1 | BSD-3-Clause |
| `its-fine` | 2.1.1 | MIT |
| `jetbrains-mono` | 1.0.6 | MIT |
| `js-base64` | 3.9.4 | BSD-3-Clause |
| `js-tokens` | 4.0.0 | MIT |
| `loose-envify` | 1.4.0 | MIT |
| `lucide-react` | 1.61.0 | ISC |
| `object-assign` | 4.1.1 | MIT |
| `prop-types` | 15.8.1 | MIT |
| `react` | 19.3.1 | MIT |
| `react-dom` | 19.3.1 | MIT |
| `react-draggable` | 4.7.2 | MIT |
| `react-grid-layout` | 2.3.0 | MIT |
| `react-is` | 16.13.1 | MIT |
| `react-remove-scroll` | 2.7.2 | MIT |
| `react-remove-scroll-bar` | 2.3.8 | MIT |
| `react-resizable` | 3.2.0 | MIT |
| `react-router` | 7.18.5 | MIT |
| `react-router-dom` | 7.18.5 | MIT |
| `react-style-singleton` | 2.2.3 | MIT |
| `react-use-measure` | 2.1.7 | MIT |
| `resize-observer-polyfill` | 1.5.1 | MIT |
| `scheduler` | 0.28.0 | MIT |
| `seroval` | 1.6.12 | MIT |
| `seroval-plugins` | 1.6.12 | MIT |
| `set-cookie-parser` | 2.7.2 | MIT |
| `solid-js` | 1.9.13 | MIT |
| `solid-transition-group` | 0.2.3 | MIT |
| `sonner` | 2.0.8 | MIT |
| `suspend-react` | 0.1.3 | MIT |
| `tailwind-merge` | 3.7.0 | MIT |
| `three` | 0.187.0 | MIT |
| `tslib` | 2.8.1 | 0BSD |
| `tw-animate-css` | 1.4.0 | MIT |
| `use-callback-ref` | 1.3.3 | MIT |
| `use-sidecar` | 1.1.3 | MIT |
| `use-sync-external-store` | 1.7.0 | MIT |
| `yaml` | 2.9.1 | ISC |
| `zustand` | 5.1.0 | MIT |

## Fonts

The console bundles the Inter and JetBrains Mono typefaces (`@fontsource/inter`,
`@fontsource/jetbrains-mono`), both under the SIL Open Font License 1.1. The
terminal uses the full JetBrains Mono build from the `jetbrains-mono` package (the
font is OFL-1.1; the npm package that carries it declares MIT for its own packaging). The OFL
text is in `licenses/texts/common/OFL-1.1.txt` and ships alongside the fonts in
the built console. Reserved Font Names must not be reused by derived works.

## UI packages that publish no licence file

These declare a licence in `package.json` but ship no licence file in their npm
tarball. The declared licence and copyright holder are recorded here, and the
canonical text for that licence is in `licenses/texts/common/`.

| package | version | declared licence | copyright holder |
|---|---|---|---|
| `@react-three/fiber` | 9.8.2 | MIT | Paul Henschel |
| `react-remove-scroll-bar` | 2.3.8 | MIT | Anton Korzunov |

## Components bundled inside UI packages

Third-party code a UI package ships inside its own tarball. Its licence text is in
`licenses/texts/npm/<package>/<component>-LICENSE`, or its notice in `<component>-NOTICE` there; where the
package ships no text for it, the canonical text is in `licenses/texts/common/` (list: `licenses/bundled-in-ui-packages.tsv`).

| package | component | version | licence |
|---|---|---|---|
| `@novnc/novnc` | pako | 1.0.3, the ES-module port noVNC vendors | MIT |
| `@novnc/novnc` | des | 1.7.0, core/crypto/des.js | BSD-2-Clause AND LicenseRef-noVNC-des |
| `@novnc/novnc` | keysymdef | 1.7.0, core/input/keysymdef.js, generated from X.Org keysymdef.h | MIT-open-group AND HPND |
| `@novnc/novnc` | xtscancodes | 1.7.0, core/input/xtscancodes.js, generated by keycodemapdb, BSD-3-Clause elected from its dual licence | BSD-3-Clause |

## In-tree components derived from third-party projects

Not dependencies — third-party source adapted into this repository, and therefore
carrying that upstream project's notice-retention obligation into every build.

| path | upstream | licence |
|---|---|---|
| `ui/src/app/components/ui/` | shadcn/ui — https://ui.shadcn.com | MIT, Copyright (c) 2023 shadcn |
| `ui/e2e/demo/assets/player/` | asciinema-player 3.16.0 | Apache-2.0 |
| `internal/contentscan/gitleaks/` | gitleaks v8.30.1 rule data (`config/gitleaks.toml`, unmodified) — https://github.com/gitleaks/gitleaks | MIT, Copyright (c) 2019 Zachary Rice; text in `licenses/texts/in-tree/gitleaks/LICENSE` |

## Components invoked as separate processes, not linked

The agent container images apt-install `asciinema` (GPL-3.0), which `wardyn-rec`
executes as a subprocess and never links. Publishing those images nonetheless
conveys that binary; see `deploy/images/THIRD-PARTY-GPL.md` for the corresponding
source offer covering it and every other GPL/LGPL package in the base images.

The reference Linux VM guest image (`deploy/images/vm-linux`, not published) copies Tetragon v1.8.0
unmodified when you build it: the binary under Apache-2.0, the BPF objects under the terms in Tetragon's
`bpf/COPYING`. The licence texts and the source link are in the built image at
`/usr/share/doc/wardyn-sensor/tetragon/`. Whoever publishes an image built from it conveys Tetragon.
