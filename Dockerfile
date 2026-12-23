FROM golang:1.27 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY . .
# The caches are shared by all builds on this machine, so a new commit or branch
# only compiles what changed.
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/shirimiri ./cmd/shirimiri

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/shirimiri /shirimiri
EXPOSE 8080
ENTRYPOINT ["/shirimiri"]
CMD ["serve"]
