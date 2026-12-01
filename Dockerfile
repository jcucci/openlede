FROM --platform=$BUILDPLATFORM golang:1.27-alpine AS builder

ARG TARGETOS=linux
ARG TARGETARCH

WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} go build -trimpath -ldflags="-s -w" -o /out/openlede ./cmd/openlede

FROM alpine:3.21

RUN apk add --no-cache ca-certificates tzdata \
 && adduser -D -u 10001 openlede

WORKDIR /app
COPY --from=builder /out/openlede /usr/local/bin/openlede
COPY config.example.yaml /app/config.example.yaml

RUN mkdir -p /data && chown openlede:openlede /data
USER openlede

ENV OPENLEDE_DB=/data/openlede.db \
    OPENLEDE_ADDR=:8080

VOLUME ["/data"]
EXPOSE 8080

ENTRYPOINT ["openlede"]
# Uses /app/config.yaml automatically when mounted; falls back cleanly to built-in defaults otherwise.
CMD ["run"]
