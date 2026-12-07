# Guided setup and life of statefs cloud clusters (cmd/statefs-clusters).
# This file is separate from the root Makefile. Run it from the
# repository root:
#
#   make -f deploy/clusters.mk cluster-setup NAME=demo
#   make -f deploy/clusters.mk cluster-setup NAME=demo VALUES=demo.yaml ARGS=--non-interactive
#   make -f deploy/clusters.mk cluster-render NAME=demo
#   make -f deploy/clusters.mk cluster-plan NAME=demo
#   make -f deploy/clusters.mk cluster-apply NAME=demo
#   make -f deploy/clusters.mk cluster-upgrade NAME=demo ARGS="--set image_tag=v0.7.1"
#   make -f deploy/clusters.mk cluster-destroy NAME=demo
#   make -f deploy/clusters.mk cluster-portal
#   make -f deploy/clusters.mk images REGISTRY=docker.io/acme
#
# NAME    the cluster folder under statefs-clusters/ (required where shown)
# VALUES  a values file for setup and upgrade (--values)
# REGISTRY  the registry path for `images`, for example docker.io/acme
# TAG       the image tag for `images`. Default: the checkout's release
#           tag (v*) when HEAD is on one, else its 7-character commit.
#           The setup's default image_tag is the same value.
# ARGS    more arguments for the tool, for example --save-secrets,
#         --dry-run or "-- -target=module.dns" for Terraform
#
# Guide: docs/guides/cluster-folders.md

comma := ,
ROOT   := $(abspath $(dir $(lastword $(MAKEFILE_LIST)))/..)
TOOL   := $(ROOT)/bin/statefs-clusters
NAME   ?=
VALUES ?=
ARGS   ?=

values_flag = $(if $(VALUES),--values $(abspath $(VALUES)))
need_name   = $(if $(NAME),,$(error NAME is required, for example NAME=demo))

REGISTRY ?=
TAG      ?= $(shell cd $(ROOT) && (git describe --tags --exact-match --match 'v*' HEAD 2>/dev/null || git rev-parse --short=7 HEAD))
IMAGES   := directory member query console user-console

.PHONY: images images-build images-push
.PHONY: cluster-help cluster-tool cluster-setup cluster-render cluster-upgrade \
        cluster-rollback cluster-plan cluster-apply cluster-destroy cluster-list \
        cluster-show cluster-kubeconfig cluster-portal

cluster-help:
	@sed -n '2,20p' $(lastword $(MAKEFILE_LIST)) | sed 's/^# \{0,1\}//'

# The tool is always rebuilt: go build is fast when nothing changed.
cluster-tool:
	@cd $(ROOT) && go build -o $(TOOL) ./cmd/statefs-clusters

cluster-setup: cluster-tool
	$(need_name)
	cd $(ROOT) && $(TOOL) setup $(NAME) $(values_flag) $(ARGS)

cluster-render: cluster-tool
	$(need_name)
	cd $(ROOT) && $(TOOL) render $(NAME) $(ARGS)

cluster-upgrade: cluster-tool
	$(need_name)
	cd $(ROOT) && $(TOOL) upgrade $(NAME) $(values_flag) $(ARGS)

cluster-rollback: cluster-tool
	$(need_name)
	cd $(ROOT) && $(TOOL) rollback $(NAME) $(ARGS)

cluster-plan cluster-apply cluster-destroy: cluster-%: cluster-tool
	$(need_name)
	cd $(ROOT) && $(TOOL) $* $(NAME) $(ARGS)

cluster-show cluster-kubeconfig: cluster-%: cluster-tool
	$(need_name)
	cd $(ROOT) && $(TOOL) $* $(NAME) $(ARGS)

cluster-list: cluster-tool
	cd $(ROOT) && $(TOOL) list $(ARGS)

cluster-portal: cluster-tool
	cd $(ROOT) && $(TOOL) portal $(ARGS)

# The five statefs images, for linux/amd64 nodes. `images` builds and
# pushes them; sign in to the registry first (docker login).
images: images-push

images-build:
	$(if $(REGISTRY),,$(error REGISTRY is required, for example REGISTRY=docker.io/acme))
	cd $(ROOT) && for i in directory member query; do \
	  docker buildx build --platform linux/amd64 --load -f deploy/docker/Dockerfile.$$i -t $(REGISTRY)/statefs-$$i:$(TAG) . || exit 1; done
	cd $(ROOT) && docker buildx build --platform linux/amd64 --load -t $(REGISTRY)/statefs-console:$(TAG) ui
	cd $(ROOT) && docker buildx build --platform linux/amd64 --load -t $(REGISTRY)/statefs-user-console:$(TAG) user-ui
	@echo "built $(REGISTRY)/statefs-{$(subst $(eval) ,$(comma),$(IMAGES))}:$(TAG)"

images-push: images-build
	for i in $(IMAGES); do docker push $(REGISTRY)/statefs-$$i:$(TAG) || exit 1; done
	@echo "pushed tag $(TAG). Use image_registry = \"$(REGISTRY)\" and image_tag = \"$(TAG)\"."
