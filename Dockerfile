FROM golang:1.26.12 AS build

WORKDIR /app

COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN make

FROM ubuntu:noble-20261120.1 AS base

COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/
COPY --from=build /app/bin/dash-proxy /usr/local/bin/

EXPOSE 80 443

# CVE-2026-136270 (glibc, HIGH) is fixed in 2.39-0ubuntu8.13, which no noble base
# tag ships yet. Drop this layer once the FROM tag above carries libc6 >= 8.13.
RUN apt-get update \
    && apt-get install -y --no-install-recommends --only-upgrade libc6 libc-bin \
    && for pkg in libc6 libc-bin; do \
         dpkg --compare-versions "$(dpkg-query -W -f='${Version}' "$pkg")" ge 2.39-0ubuntu8.13 \
           || { echo "$pkg is below 2.39-0ubuntu8.13" >&2; exit 1; }; \
       done \
    && rm -rf /var/lib/apt/lists/*

# ubuntu:noble already ships a uid-1000 `ubuntu` user, so this lands on uid 1001
# under either name. That is what lets the gem copy the old kamal-proxy-config
# volume into dash-proxy-config with `cp -a` and no chown: the owning uid is
# unchanged by the rename.
RUN useradd dash-proxy \
    && mkdir -p /home/dash-proxy/.config/dash-proxy \
    && chown -R dash-proxy:dash-proxy /home/dash-proxy

USER dash-proxy:dash-proxy

CMD ["dash-proxy", "run"]
