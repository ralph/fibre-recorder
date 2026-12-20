FROM --platform=$BUILDPLATFORM golang:1.27-alpine3.25 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG TARGETOS TARGETARCH VERSION=dev COMMIT=none
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath \
    -ldflags "-s -w -X github.com/ralph/fibre-recorder/internal/buildinfo.Version=$VERSION -X github.com/ralph/fibre-recorder/internal/buildinfo.Commit=$COMMIT" \
    -o /out/fibre-recorder ./cmd/fibre-recorder

# Alpine 3.25 with its ffmpeg 9.1 (decision 54).
FROM alpine:3.25
# tzdata: TZ decides the dates in the names of the recordings' folders.
RUN apk add --no-cache ca-certificates ffmpeg tzdata \
    && install -d -o 1000 -g 1000 /config /recordings \
    && install -d /usr/share/doc/fibre-recorder/alpine \
    && apk list --installed | sort >/usr/share/doc/fibre-recorder/alpine/packages.txt
COPY --from=build /out/fibre-recorder /usr/local/bin/
COPY LICENSE THIRD_PARTY_NOTICES /usr/share/doc/fibre-recorder/
COPY packaging/licenses /usr/share/doc/fibre-recorder/alpine/
USER 1000:1000
EXPOSE 8080
HEALTHCHECK --interval=60s --timeout=5s --start-period=120s --start-interval=2s CMD ["fibre-recorder", "healthcheck"]
ENTRYPOINT ["fibre-recorder"]
CMD ["serve"]
