// Release build definition.
//
// Releases are built on a workstation, not in CI: the multi-platform release
// target runs on the persistent gpt-image-linux-builder created by
// deploy/buildx-builder.sh (arm64 is emulated locally when no native remote node
// is attached). deploy/docker-release.sh wraps this file:
//
//   deploy/docker-release.sh --local          # amd64 image into the local daemon
//   deploy/docker-release.sh --push --promote-latest
//                                             # multi-arch push to ${IMAGE}:${TAG}
//
// or directly:
//
//   TAG=$(tr -d '\n' < VERSION) VCS_REF=$(git rev-parse HEAD) \
//     docker buildx bake --builder gpt-image-linux-builder --push release
//
// EXPORT_CACHE=false skips the registry cache export when the builder's local
// cache is already warm (it only pays off after `buildx prune` or on a new host).

variable "IMAGE" {
  default = "ghcr.io/z1rconium/gpt-image-linux"
}

variable "CACHE_IMAGE" {
  default = "ghcr.io/z1rconium/gpt-image-linux-build-cache"
}

variable "TAG" {
  default = "dev"
}

variable "VCS_REF" {
  default = "unknown"
}

variable "EXPORT_CACHE" {
  default = "true"
}

variable "GO_PGO" {
  default = "auto"
}

variable "EMBED_FRONTEND" {
  default = "true"
}

variable "APK_MIRROR" {
  default = ""
}

variable "GOPROXY" {
  default = ""
}

variable "LOCAL_COMPRESSION" {
  default = "gzip"
}

target "_common" {
  context    = "."
  dockerfile = "Dockerfile"
  args = {
    APP_VERSION    = TAG
    VCS_REF        = VCS_REF
    GO_PGO         = GO_PGO
    EMBED_FRONTEND = EMBED_FRONTEND
    APK_MIRROR     = APK_MIRROR
    GOPROXY        = GOPROXY
  }
  # Attestation manifests would show up as unknown/unknown platforms on GHCR.
  attest = [
    "type=provenance,disabled=true",
    "type=sbom,disabled=true",
  ]
}

target "_release" {
  inherits = ["_common"]
  # Registry cache: the multi-platform release target writes both platforms
  # into ${CACHE_IMAGE}. The per-arch refs are still imported so a builder that
  # only has them (or a stale one) starts warm; a ref that does not exist yet
  # logs a "not found" importer error but does not fail the build.
  cache-from = [
    "type=registry,ref=${CACHE_IMAGE}",
    "type=registry,ref=${CACHE_IMAGE}:amd64",
    "type=registry,ref=${CACHE_IMAGE}:arm64",
  ]
}

// Multi-arch image pushed to GHCR from one builder (add --push on the command line).
target "release" {
  inherits  = ["_release"]
  platforms = ["linux/amd64", "linux/arm64"]
  tags      = ["${IMAGE}:${TAG}"]
  cache-to = equal(EXPORT_CACHE, "true") ? [
    "type=registry,ref=${CACHE_IMAGE},mode=max,compression=zstd,oci-mediatypes=true,image-manifest=true,ignore-error=true",
  ] : []
}

// Single-platform image loaded into the local daemon for smoke testing.
// deploy/docker-release.sh --local overrides `platforms` with the host
// architecture, because the Go stage links musl libs for the target platform
// and the other architecture would run the whole CGO compile under QEMU:
//   docker buildx bake --load local                              (amd64 default)
//   docker buildx bake --load --set local.platform=linux/arm64 local
target "_local" {
  inherits  = ["_common"]
  output    = equal(LOCAL_COMPRESSION, "zstd") ? ["type=docker,compression=zstd,force-compression=true,oci-mediatypes=true"] : []
}

target "local" {
  inherits  = ["_local"]
  platforms = ["linux/amd64"]
  tags      = ["gpt-image-panel:${TAG}"]
}

// Single-platform cross-compiled arm64 image loaded locally for QEMU verification:
//   docker buildx bake --load local-arm64
target "local-arm64" {
  inherits  = ["_local"]
  platforms = ["linux/arm64"]
  tags      = ["gpt-image-panel:${TAG}-arm64"]
}
