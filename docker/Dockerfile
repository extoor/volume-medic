# volume-medic: a static Go binary on an empty image, UID 65532. The kubelet checks /healthz.
# Base images are pinned by digest; Dependabot proposes updates.

FROM --platform=$BUILDPLATFORM golang:1.27.5-alpine@sha256:116c17d8c68fa18fe4d06e6701246279c4640780f2b45d91282fa33b3bc8e3b1 AS build
ARG TARGETOS TARGETARCH TARGETVARIANT
ARG VERSION=dev
WORKDIR /src
COPY go.mod ./
COPY *.go ./
# no modules to download: the program uses the standard library only
# GOARM from the variant (linux/arm/v7 -> 7); empty for other platforms
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH GOARM=${TARGETVARIANT#v} GOTOOLCHAIN=local go build -trimpath -buildvcs=false \
      -ldflags "-s -w -X main.version=$VERSION" -o /out/volume-medic . \
 && go version -m /out/volume-medic

FROM scratch
COPY --from=build /out/volume-medic /volume-medic
USER 65532:65532
ENTRYPOINT ["/volume-medic"]
