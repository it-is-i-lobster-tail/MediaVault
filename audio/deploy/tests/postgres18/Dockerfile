FROM golang@sha256:0927a69e8e51ee2a7c8a9eebd81faf0dc9b363f3192a7e84f8c9b41635565f3c AS build
RUN apt-get update && apt-get install -y --no-install-recommends libpq-dev libssl-dev
COPY main.go /src/main.go
RUN --network=none cd /src && go build -tags postgres18 -o /probe main.go

FROM postgres@sha256:64c8b0d31e4ab6ea665e8426ea406a94bf52de3c05b3a4a8bf713704eefa9328
COPY --from=build /probe /probe
COPY run.sh /probe.sh
USER postgres
ENTRYPOINT ["bash", "/probe.sh"]
