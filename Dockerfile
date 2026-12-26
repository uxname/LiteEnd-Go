# ---- build stage ----
FROM golang:1.27-alpine@sha256:8a75a689dd0c842764e6df05ff6d8a06fd2c2824f3668352f747bef28e6b39fa AS build
WORKDIR /src
# No git here: go.mod has no `replace`, the module path is public, and .git is not in
# the build context. A derived product with private Go modules (GOPRIVATE, or
# GOPROXY=direct) needs it back.
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG COMMIT=unknown
ARG BUILD_TIME=unknown
RUN CGO_ENABLED=0 GOOS=linux go build \
    -ldflags "-s -w \
      -X github.com/uxname/liteend-go/internal/version.Commit=${COMMIT} \
      -X github.com/uxname/liteend-go/internal/version.BuildTime=${BUILD_TIME}" \
    -o /out/server ./cmd/server

# ---- runtime stage (distroless static, non-root) ----
FROM gcr.io/distroless/static-debian13:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5
WORKDIR /app
COPY --from=build /out/server /app/server
# The image is the production artifact: an image run without NODE_ENV (a
# Dokploy app, a bare `docker run`) gets production posture, not the code's
# development default. The dev compose and the scale stand set it explicitly.
ENV NODE_ENV=production
EXPOSE 4000
# Migrations run programmatically at startup (embedded), so no goose CLI needed.
# The probe hits liveness (see cmd/server/main.go): a failed HEALTHCHECK makes an
# orchestrator restart the container, so it must not depend on the database.
# The start period outlasts the wait for the migration lock (5 min): a success ends it
# early, but a long migration must not get the container killed half-way.
# Traffic gating is the proxy's job, against /readyz.
HEALTHCHECK --interval=30s --timeout=10s --retries=3 --start-period=10m \
    CMD ["/app/server", "-healthcheck"]
ENTRYPOINT ["/app/server"]
