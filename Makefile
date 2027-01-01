# AIX Machine Config Operator
GO       ?= go
GOFLAGS  ?= -mod=vendor
VERSION  ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo 0.0.0-dev)
LDFLAGS  := -s -w -X github.com/reuna-labs/aix-machine-config-operator/pkg/version.Version=$(VERSION)
# containers/image (pulled in through MCO packages) needs cgo/gpgme unless
# built with its pure-Go OpenPGP implementation, as the MCO itself is.
TAGS     := containers_image_openpgp
# The operator image: no image is published, so build your own, for example
# make image IMAGE=registry.example.com/me/amco:v1
IMAGE    ?=
OUT      := _output
# What the manifests carry instead of an image; no registry is ever asked for it.
NO_IMAGE := AMCO_IMAGE_NOT_SET

export GOFLAGS

.PHONY: all operator gateway agent-aix test vet verify policy-test image require-image manifests deploy check-manifests check-upstream-copies clean

all: operator gateway agent-aix

operator:
	CGO_ENABLED=0 $(GO) build -tags $(TAGS) -ldflags '$(LDFLAGS)' -o $(OUT)/linux/$(shell $(GO) env GOARCH)/aix-machine-config-operator ./cmd/aix-machine-config-operator

# The AIX service gateway (Linux; ships in the operator image).
gateway:
	CGO_ENABLED=0 $(GO) build -ldflags '$(LDFLAGS)' -o $(OUT)/linux/$(shell $(GO) env GOARCH)/aix-service-gateway ./cmd/aix-service-gateway

# The node agent for AIX on Power (GOOS=aix only supports ppc64).
agent-aix:
	GOOS=aix GOARCH=ppc64 CGO_ENABLED=0 $(GO) build -ldflags '$(LDFLAGS)' -o $(OUT)/aix/ppc64/amco-agent ./cmd/amco-agent

test:
	$(GO) test -tags $(TAGS) ./...

vet:
	$(GO) vet -tags $(TAGS) ./...
	GOOS=aix GOARCH=ppc64 CGO_ENABLED=0 $(GO) vet ./cmd/amco-agent ./pkg/agent ./pkg/aix ./pkg/rendered ./pkg/nodestate ./pkg/svcgw ./pkg/svcproxy

# The agent must stay free of MCO and containers/image dependencies so it
# cross-compiles for AIX without vendor patches.
verify: vet test check-manifests
	@if GOOS=aix GOARCH=ppc64 $(GO) list -deps ./cmd/amco-agent | grep -E 'github.com/openshift/|github.com/containers/'; then \
		echo "amco-agent must not depend on the packages above" >&2; exit 1; fi
	@test -z "$$(gofmt -l cmd pkg)" || { gofmt -l cmd pkg; exit 1; }

# The admission policy in the kube-apiserver's own CEL engine. A module of its
# own (not vendored); -count=1 because go test does not notice a changed
# manifest outside that module.
policy-test:
	cd hack/policy-check && GOFLAGS=-mod=readonly $(GO) test -count=1 ./...

require-image:
	@case "$(IMAGE)" in \
	""|*$(NO_IMAGE)*|quay.io/example/*) \
		echo "IMAGE is not set. No AMCO image is published: build one with 'make image IMAGE=<registry>/<name>:<tag>'," >&2; \
		echo "push it, and pass the same IMAGE here." >&2; exit 1;; \
	esac

image: require-image
	podman build -t $(IMAGE) -f Dockerfile .

# The manifests with IMAGE filled in, in $(OUT)/manifests.
manifests: require-image
	@rm -rf $(OUT)/manifests && mkdir -p $(OUT)/manifests
	@for f in manifests/*.yaml; do sed 's|$(NO_IMAGE)|$(IMAGE)|' $$f >$(OUT)/$$f || exit 1; done

# Installs or updates AMCO in the cluster oc is logged in to. The CRD goes
# first: the default pool cannot be created before it is established.
deploy: manifests
	oc apply -f $(OUT)/manifests/00-namespace.yaml -f $(OUT)/manifests/01-crd.yaml
	oc wait --for condition=established --timeout=60s crd/aixconfigpools.amco.reuna-labs.io
	oc apply -f $(OUT)/manifests

# Every manifest parses, and every image of ours is filled in by `manifests`.
check-manifests:
	$(GO) test -count=1 -tags $(TAGS) ./manifests
	@$(MAKE) -s manifests IMAGE=registry.invalid/amco:check
	@! grep -rn '$(NO_IMAGE)' $(OUT)/manifests

# Compare pkg/upstream copies with the pinned MCO source (needs network).
check-upstream-copies:
	hack/check-upstream-copies.sh

clean:
	rm -rf $(OUT)
