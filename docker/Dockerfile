# volume-medic: a static Go binary on an empty image, UID 65532. The kubelet checks /healthz.
# Base images are pinned by digest; Dependabot proposes updates.

FROM --platform=$BUILDPLATFORM golang:1.27.5-alpine@sha256:8a75a689dd0c842764e6df05ff6d8a06fd2c2824f3668352f747bef28e6b39fa AS build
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
