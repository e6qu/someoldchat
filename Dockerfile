# syntax=mirror.gcr.io/docker/dockerfile:1@sha256:572cebbc2b15e6f84c077742952674889cb63cd5e9b80abdffcbe587b6f19183
# The Dockerfile frontend comes from Google's Docker Hub mirror and the Go image
# from the Amazon ECR Public copy of Docker's official images, both pinned to the
# digest Docker Hub serves: Docker Hub limits anonymous pulls per address, and
# the shared CI runners exhaust it.
FROM --platform=$BUILDPLATFORM public.ecr.aws/docker/library/golang:1.27.4-bookworm@sha256:ce59b41415e2524ae99926fe1f37ce48ba8c194dcbd2a56a65436cdcefa2bd34 AS build

ARG TARGETOS
ARG TARGETARCH
ARG RELEASE_REVISION

WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN test -n "$RELEASE_REVISION" && \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags="-s -w -X main.releaseRevision=$RELEASE_REVISION" -o /out/sameoldchat ./cmd/server

FROM gcr.io/distroless/static-debian13:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5

COPY --from=build /out/sameoldchat /sameoldchat

EXPOSE 8080
USER nonroot:nonroot
ENTRYPOINT ["/sameoldchat"]
