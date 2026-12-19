FROM --platform=$BUILDPLATFORM golang:1.27-trixie AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG TARGETOS TARGETARCH VERSION=dev COMMIT=none
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath \
    -ldflags "-s -w -X github.com/ralph/fibre-recorder/internal/buildinfo.Version=$VERSION -X github.com/ralph/fibre-recorder/internal/buildinfo.Commit=$COMMIT" \
    -o /out/fibre-recorder ./cmd/fibre-recorder

# Debian 14 (forky), testing until its release: ffmpeg 9.1 (decision 43).
FROM debian:forky-slim
# tzdata: TZ decides the dates in the names of the recordings' folders.
RUN apt-get update \
    && apt-get install -y --no-install-recommends ca-certificates ffmpeg tzdata \
    && rm -rf /var/lib/apt/lists/* /var/log/* \
    && install -d -o 1000 -g 1000 /config /recordings
COPY --from=build /out/fibre-recorder /usr/local/bin/
COPY LICENSE THIRD_PARTY_NOTICES /usr/share/doc/fibre-recorder/
USER 1000:1000
EXPOSE 8080
HEALTHCHECK --interval=60s --timeout=5s --start-period=120s --start-interval=2s CMD ["fibre-recorder", "healthcheck"]
ENTRYPOINT ["fibre-recorder"]
CMD ["serve"]
