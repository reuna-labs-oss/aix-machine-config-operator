# Operator image. It also carries the AIX service gateway, which
# manifests/09-service-gateway-deployment.yaml runs with
# command: [/usr/bin/aix-service-gateway]. The AIX agent is a separate binary
# (make agent-aix) that is installed on AIX nodes, not shipped in this image.
FROM docker.io/library/golang:1.26 AS build
WORKDIR /src
COPY . .
RUN make operator gateway OUT=/out

FROM registry.access.redhat.com/ubi9/ubi-minimal:latest
COPY --from=build /out/linux/*/aix-machine-config-operator /usr/bin/aix-machine-config-operator
COPY --from=build /out/linux/*/aix-service-gateway /usr/bin/aix-service-gateway
USER 65532:65532
ENTRYPOINT ["/usr/bin/aix-machine-config-operator"]
