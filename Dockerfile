# Build with pixi, ship only the prod environment.
#
# The default environment carries the Go toolchain, which is 271MB of its 316MB
# and useless at runtime. prod is 36MB and holds just brev.
FROM ghcr.io/prefix-dev/pixi:0.82.1-bookworm-slim AS build

WORKDIR /app
COPY pixi.toml pixi.lock ./
RUN pixi install --locked --all

COPY . .
RUN pixi run -e default go build -o /app/brev-scaleset .

# The hook activates the environment, which is what puts brev on PATH and sets
# up conda's library paths. The trailing exec hands it the container's command.
RUN pixi shell-hook -e prod > /shell-hook.sh \
 && echo 'exec "$@"' >> /shell-hook.sh

FROM debian:bookworm-slim

# Both this service and brev talk HTTPS, and slim images ship no CA bundle.
RUN apt-get update \
 && apt-get install -y --no-install-recommends ca-certificates \
 && rm -rf /var/lib/apt/lists/*

# The prefix has to stay /app/.pixi/envs/prod. The hook hardcodes it, and conda
# libraries are located relative to it.
COPY --from=build /app/.pixi/envs/prod /app/.pixi/envs/prod
COPY --from=build /app/brev-scaleset /app/brev-scaleset
COPY --from=build /shell-hook.sh /shell-hook.sh

WORKDIR /app
EXPOSE 8080

ENTRYPOINT ["/bin/bash", "/shell-hook.sh"]
CMD ["/app/brev-scaleset"]
