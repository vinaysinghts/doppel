FROM mcr.microsoft.com/devcontainers/go:1-1.24-bookworm
# The image lists a package source for yarn whose signing key is not accepted
# any more. apt then refuses to update, and installing Docker fails. We don't use yarn.
RUN rm -f /etc/apt/sources.list.d/yarn.list /etc/apt/sources.list.d/yarn.sources
# In the image, so it is there from the first moment.
RUN GOBIN=/usr/local/bin GOCACHE=/tmp/c GOMODCACHE=/tmp/m go install sigs.k8s.io/kind@v0.30.0 && chmod -R u+w /tmp/m && rm -rf /tmp/c /tmp/m
# The image has its own Go and forbids others. Let go fetch the version that
# go.mod asks for when that one is newer.
ENV GOTOOLCHAIN=auto
