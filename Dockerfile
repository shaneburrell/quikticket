# --- build stage -----------------------------------------------------------------
FROM golang:1.27.3-alpine@sha256:b8c9b82affbbb82a020bbcf998dad2ba9516944ac7e883524642a481a9505e9c AS build

RUN apk add --no-cache ca-certificates tzdata git

WORKDIR /src

# Dependencies first for layer caching.
COPY go.mod go.sum ./
RUN go mod download

COPY . .

ARG VERSION=dev
ARG COMMIT=none
ARG BUILD_DATE=unknown

RUN CGO_ENABLED=0 GOOS=linux go build -trimpath \
      -ldflags "-s -w \
        -X github.com/shaneburrell/quikticket/internal/version.Version=${VERSION} \
        -X github.com/shaneburrell/quikticket/internal/version.Commit=${COMMIT} \
        -X github.com/shaneburrell/quikticket/internal/version.Date=${BUILD_DATE}" \
      -o /out/quikticket ./cmd/quikticket

# distroless has no mkdir and nonroot (65532) cannot create /var/lib at runtime,
# so an unprepared dir meant every attachment upload died with EACCES (500).
RUN mkdir -p /out/rootfs/var/lib/quikticket/attachments && chown -R 65532:65532 /out/rootfs/var

# --- test stage ------------------------------------------------------------------
FROM golang:1.27.3-alpine@sha256:b8c9b82affbbb82a020bbcf998dad2ba9516944ac7e883524642a481a9505e9c AS test
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN go vet ./... && go test ./...

# --- runtime stage ---------------------------------------------------------------
FROM gcr.io/distroless/static-debian13:nonroot@sha256:d62067879de890a1def9da0e7766b7d20810a5e5555cef8506b752437d7a3e88

COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/
COPY --from=build /usr/share/zoneinfo /usr/share/zoneinfo
COPY --from=build /out/quikticket /usr/local/bin/quikticket
COPY --from=build --chown=65532:65532 /out/rootfs/var/lib/quikticket /var/lib/quikticket

ENV QUIK_ENV=prod \
    QUIK_HTTP_ADDR=:8080 \
    QUIK_STORAGE_DIR=/var/lib/quikticket/attachments
EXPOSE 8080
USER nonroot:nonroot
ENTRYPOINT ["/usr/local/bin/quikticket"]
CMD ["serve"]
