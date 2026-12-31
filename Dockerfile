FROM node:24-trixie-slim AS dashboard
WORKDIR /src/frontend
COPY frontend/package.json frontend/package-lock.json ./
RUN npm ci --ignore-scripts --no-audit --no-fund
COPY frontend ./
RUN npm run build

# DuckDB is a prebuilt static library, which needs cgo and glibc. The binaries
# link everything, so that the final image needs no shell or C library. The tags
# replace the parts of Go that would look for glibc at run time.
FROM golang:1.27-trixie AS server
WORKDIR /src
COPY backend/go.mod backend/go.sum ./
RUN go mod download
COPY backend ./
COPY --from=dashboard /src/backend/internal/web/dist ./internal/web/dist
RUN CGO_ENABLED=1 go build -trimpath -tags=netgo,osusergo \
    -ldflags="-s -w -linkmode=external -extldflags=-static" -o /out/ ./cmd/... && mkdir /data
# The licenses of what the binaries contain ask for a copy.
RUN go list -deps -f '{{with .Module}}{{if .Version}}{{.Path}}@{{.Version}} {{.Dir}}{{end}}{{end}}' ./cmd/... | sort -u | \
    while read -r module dir; do \
        mkdir -p "/licenses/$module" && \
        find "$dir" -maxdepth 1 -type f \( -iname 'licen[sc]e*' -o -iname 'notice*' -o -iname 'copying*' \) -exec cp {} "/licenses/$module/" \; || exit 1; \
    done && \
    cp /usr/local/go/LICENSE /licenses/go && cp /usr/share/doc/libc6-dev/copyright /licenses/glibc && \
    cp /usr/share/doc/libstdc++-*-dev/copyright /licenses/libstdc++

FROM gcr.io/distroless/static-debian13:nonroot
COPY --from=server /out/ /
COPY --from=server /licenses /licenses
COPY LICENSE /licenses/logwren
# A new volume takes its ownership from this directory.
COPY --from=server --chown=nonroot:nonroot /data /data
# Reachable from other containers. What else can connect is up to the published ports.
ENV LOGWREN_DATA_DIR=/data LOGWREN_ADDR=:8080
USER 65532
VOLUME /data
EXPOSE 8080
ENTRYPOINT ["/logwren"]
