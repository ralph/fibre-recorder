FROM --platform=$BUILDPLATFORM golang:1.27.5-trixie@sha256:0927a69e8e51ee2a7c8a9eebd81faf0dc9b363f3192a7e84f8c9b41635565f3c AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd cmd
COPY internal internal
ARG TARGETOS TARGETARCH VERSION=dev COMMIT=none
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath \
    -ldflags "-s -w -X fibre-recorder/internal/buildinfo.Version=$VERSION -X fibre-recorder/internal/buildinfo.Commit=$COMMIT" \
    -o /out/fibre-recorder ./cmd/fibre-recorder

FROM debian:trixie-slim@sha256:8aa5a7bf5a1955bddbe7d74fcdd0b91ab30e74362a8b73af672b0481b35b44a0
# tzdata: TZ decides the dates in the names of the recordings' folders.
RUN apt-get update \
    && apt-get install -y --no-install-recommends ca-certificates ffmpeg tzdata \
    && rm -rf /var/lib/apt/lists/* /var/log/* \
    && install -d -o 1000 -g 1000 /config /recordings
COPY --from=build /out/fibre-recorder /usr/local/bin/
USER 1000:1000
EXPOSE 8080
HEALTHCHECK --interval=60s --timeout=5s --start-period=120s --start-interval=2s CMD ["fibre-recorder", "healthcheck"]
ENTRYPOINT ["fibre-recorder"]
CMD ["serve"]
