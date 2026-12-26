variable "IMAGE" {}
variable "VERSION" {}
variable "REVISION" {}
variable "REPO" {}
variable "ARCH" {}
variable "PUSH" {
  default = "false"
}
variable "CACHE_WRITE" {
  default = "false"
}

target "_common" {
  context   = "."
  platforms = ["linux/${ARCH}"]
  args = {
    VERSION = VERSION
  }
  labels = {
    "org.opencontainers.image.source"   = "https://github.com/${REPO}"
    "org.opencontainers.image.revision" = REVISION
    "org.opencontainers.image.version"  = VERSION
  }
  output     = ["type=image,name=${IMAGE},push-by-digest=true,name-canonical=true,push=${PUSH}"]
  cache-from = ["type=registry,ref=${IMAGE}:buildcache-${ARCH}"]
}

target "runtime" {
  inherits = ["_common"]
  target   = "runtime"
  cache-to = CACHE_WRITE == "true" ? ["type=registry,ref=${IMAGE}:buildcache-${ARCH},mode=max,image-manifest=true,oci-mediatypes=true,compression=zstd,ignore-error=true"] : []
}

target "rockchip" {
  inherits = ["_common"]
  target   = "rockchip"
  # Shares backend, frontend, and application layers with runtime in the same
  # bake graph; rockchip-media downloads in ~9s, so exporting a separate cache
  # costs more time and storage than it saves.
}
