FROM golang:1.24 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/shirimiri ./cmd/shirimiri && mkdir /out/data

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/shirimiri /shirimiri
COPY --from=build --chown=65532:65532 /out/data /data
ENV SHIRIMIRI_DATA=/data
VOLUME /data
EXPOSE 8080
ENTRYPOINT ["/shirimiri"]
CMD ["serve"]
