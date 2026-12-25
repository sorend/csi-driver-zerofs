.PHONY: all build test tidy clean docker-build docker-push install lint fmt vet release release-snapshot release-check render-manifests csi-sanity-install sanity-test e2e-test integration-test ninep-io-test ninep-relocation-test

REGISTRY ?= ghcr.io/sorend
IMAGE_NAME ?= csi-driver-zerofs
TAG ?= latest
VERSION ?= $(TAG)
GITHUB_REPOSITORY ?= sorend/csi-driver-zerofs
MANIFEST_OUTPUT_DIR ?= deploy
LDFLAGS ?= -s -w -extldflags "-static"
GOOS ?= linux
GOARCH ?= $(shell go env GOARCH)
GORELEASER ?= goreleaser
GORELEASER_IMAGE ?= goreleaser/goreleaser:latest
CSI_SANITY_VERSION ?= v5.6.0
CSI_SANITY_BIN ?= $(shell go env GOPATH)/bin/csi-sanity
K8S_VERSION ?= v1.37.0
NINEP_TEST_NAMESPACE ?= default
NINEP_TEST_POD ?=
NINEP_TEST_PATH ?= /data
GORELEASER_RUN = sh -ec 'if command -v "$(GORELEASER)" >/dev/null 2>&1; then exec "$(GORELEASER)" "$$@"; fi; exec docker run --rm -v "$(CURDIR):/workspace" -w /workspace -e GITHUB_REPOSITORY="$$GITHUB_REPOSITORY" -e GITHUB_TOKEN "$(GORELEASER_IMAGE)" "$$@"' --

all: build

build:
	CGO_ENABLED=0 GOOS=$(GOOS) GOARCH=$(GOARCH) go build -ldflags "$(LDFLAGS)" -o bin/csi-driver-zerofs ./cmd/csi-driver-zerofs

build-linux-amd64:
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -ldflags "$(LDFLAGS)" -o bin/csi-driver-zerofs-linux-amd64 ./cmd/csi-driver-zerofs

build-linux-arm64:
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -ldflags "$(LDFLAGS)" -o bin/csi-driver-zerofs-linux-arm64 ./cmd/csi-driver-zerofs

build-all: build-linux-amd64 build-linux-arm64

test:
	go test -v -race -coverprofile=coverage.out ./...

test-coverage: test
	go tool cover -html=coverage.out -o coverage.html

# csi-sanity comes from the kubernetes-csi/csi-test module; there is no
# released container image, so install the binary from source.
csi-sanity-install:
	go install github.com/kubernetes-csi/csi-test/v5/cmd/csi-sanity@$(CSI_SANITY_VERSION)

# Runs the CSI sanity suite against the driver inside a throwaway kind cluster.
sanity-test: csi-sanity-install
	CSI_SANITY_BIN="$(CSI_SANITY_BIN)" ./test/sanity/run-sanity.sh

# Runs the Kubernetes external storage e2e suite (test/e2e/storage/external)
# against the driver in a throwaway multi-node kind cluster. e2e.test is
# downloaded from the kubernetes-test tarball matching KIND_NODE_IMAGE.
e2e-test:
	K8S_VERSION="$(K8S_VERSION)" ./test/e2e/run-e2e.sh

# Requires the prepared kind-zerofs-integration cluster described in the suite.
integration-test:
	bats test/integration-test.bats

# Stops a worker in the prepared throwaway kind-zerofs-integration cluster.
ninep-relocation-test: build
	ZEROFS_RELOCATION_TEST=1 bats test/ninep-relocation.bats

# Uses a dedicated temporary directory on an existing test pod's mount.
# Requires Python 3 in the pod; does not modify the installation or create PVCs.
ninep-io-test:
	@test -n "$(NINEP_TEST_POD)" || { echo "Set NINEP_TEST_POD to a test pod with Python 3 and a mounted 9P volume"; exit 1; }
	kubectl exec -i -n "$(NINEP_TEST_NAMESPACE)" "$(NINEP_TEST_POD)" -- python3 - "$(NINEP_TEST_PATH)" < test/ninep-io.py

lint:
	golangci-lint run ./...

fmt:
	go fmt ./...

vet:
	go vet ./...

tidy:
	go mod tidy

clean:
	rm -rf bin/
	rm -f coverage.out coverage.html

docker-build:
	docker build -t $(REGISTRY)/$(IMAGE_NAME):$(TAG) .

docker-build-all:
	docker buildx build --platform linux/amd64,linux/arm64 -t $(REGISTRY)/$(IMAGE_NAME):$(TAG) .

docker-push:
	docker push $(REGISTRY)/$(IMAGE_NAME):$(TAG)

docker-build-push:
	docker buildx build --platform linux/amd64,linux/arm64 -t $(REGISTRY)/$(IMAGE_NAME):$(TAG) --push .

release-check:
	GITHUB_REPOSITORY=$(GITHUB_REPOSITORY) $(GORELEASER_RUN) check

render-manifests:
	./scripts/render-manifests.sh "$(VERSION)" "$(MANIFEST_OUTPUT_DIR)"

release-snapshot:
	GITHUB_REPOSITORY=$(GITHUB_REPOSITORY) $(GORELEASER_RUN) release --snapshot --clean --skip=publish

release:
	GITHUB_REPOSITORY=$(GITHUB_REPOSITORY) $(GORELEASER_RUN) release --clean

install:
	kubectl apply -f deploy/install.yaml

uninstall:
	kubectl delete -f deploy/install.yaml --ignore-not-found

help:
	@echo "Available targets:"
	@echo "  build             - Build the CSI driver binary"
	@echo "  build-all         - Build binaries for linux/amd64 and linux/arm64"
	@echo "  test              - Run unit tests"
	@echo "  test-coverage     - Run tests with coverage report"
	@echo "  csi-sanity-install - Install the csi-sanity binary ($(CSI_SANITY_VERSION))"
	@echo "  sanity-test       - Run csi-sanity against the driver in a kind cluster"
	@echo "  e2e-test          - Run the Kubernetes external storage e2e suite in a kind cluster ($(K8S_VERSION))"
	@echo "  integration-test  - Run the PVC lifecycle suite against kind-zerofs-integration"
	@echo "  ninep-io-test     - Check mmap and SQLite I/O on NINEP_TEST_POD (Python 3 required)"
	@echo "  ninep-relocation-test - Stop a worker and test recovery in throwaway kind-zerofs-integration"
	@echo "  lint              - Run golangci-lint"
	@echo "  fmt               - Format Go code"
	@echo "  vet               - Run go vet"
	@echo "  tidy              - Tidy go.mod and go.sum"
	@echo "  clean             - Clean build artifacts"
	@echo "  docker-build      - Build Docker image for current arch"
	@echo "  docker-build-all  - Build multi-arch Docker images (amd64, arm64)"
	@echo "  docker-push       - Push Docker image to registry"
	@echo "  docker-build-push - Build and push multi-arch Docker image"
	@echo "  release-check     - Validate the GoReleaser configuration"
	@echo "  render-manifests  - Render deploy manifests with VERSION into MANIFEST_OUTPUT_DIR"
	@echo "  release-snapshot  - Build a local GoReleaser snapshot without publishing"
	@echo "  release           - Publish the tagged container release with GoReleaser"
	@echo "  install           - Install CSI driver to Kubernetes"
	@echo "  uninstall         - Uninstall CSI driver from Kubernetes"
