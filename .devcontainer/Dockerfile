FROM mcr.microsoft.com/devcontainers/go:1-1.24-bookworm
# The image lists a package source for yarn whose signing key is not accepted
# any more. apt then refuses to update, and installing Docker fails. We don't use yarn.
RUN rm -f /etc/apt/sources.list.d/yarn.list /etc/apt/sources.list.d/yarn.sources \
    && apt-get update && apt-get install -y --no-install-recommends jq && rm -rf /var/lib/apt/lists/*
# In the image, so it is there from the first moment. Built in a folder of its own:
# this runs as root, and must leave nothing in /go that the user can't write to.
RUN GOPATH=/tmp/g GOCACHE=/tmp/g/cache GOFLAGS=-modcacherw GOBIN=/usr/local/bin \
    go install sigs.k8s.io/kind@v0.30.0 && rm -rf /tmp/g
# The image has its own Go and forbids others. Let go fetch the version that
# go.mod asks for when that one is newer.
ENV GOTOOLCHAIN=auto
