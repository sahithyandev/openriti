FROM gcr.io/distroless/static:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5

ARG TARGETOS
ARG TARGETARCH

LABEL org.opencontainers.image.source="https://github.com/openriti-platform/openriti"
LABEL org.opencontainers.image.description="OpenRiti GitHub Actions workflow engine adapter"
LABEL org.opencontainers.image.license="Apache-2.0"

WORKDIR /
COPY bin/dist/${TARGETOS}/${TARGETARCH}/github-actions-module-adapter .
USER 65532:65532
EXPOSE 8080
ENTRYPOINT ["/github-actions-module-adapter"]
