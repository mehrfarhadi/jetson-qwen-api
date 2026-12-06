FROM golang:1.26-alpine AS build
WORKDIR /src
COPY go.mod main.go ./
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /gateway .

FROM alpine:3.23
COPY --from=build /gateway /gateway
USER 65532:65532
ENTRYPOINT ["/gateway"]
