# The test image Takt runs this module's Linux jobs in, on any machine of the
# fleet (takt.yml, https://takt.now/images/). Tools only: the checkout is
# mounted at run time. Never the production image: that is the root
# Dockerfile, whose final stage has no go binary.
#
# internal/toolchain/pins_test.go pins GO_VERSION to go.mod and
# GOLANGCI_LINT_VERSION to ci.yml. No architecture is named: golang is a
# multi-arch image and golangci-lint builds from source for whichever one runs.
ARG GO_VERSION=1.26.12

FROM docker.io/library/golang:${GO_VERSION}

ARG GOLANGCI_LINT_VERSION=v2.11.3
RUN go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@${GOLANGCI_LINT_VERSION} && \
    rm -rf /root/.cache/go-build /go/pkg/mod

ENV LANG=C.UTF-8
