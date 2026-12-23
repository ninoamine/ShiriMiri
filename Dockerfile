FROM golang:1.27 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/shirimiri ./cmd/shirimiri

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/shirimiri /shirimiri
EXPOSE 8080
ENTRYPOINT ["/shirimiri"]
CMD ["serve"]
