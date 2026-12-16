# syntax=docker/dockerfile:1.7
# Easy ETL console: static Angular build served by nginx. Build context: web/.

# Built natively on the build platform: the output is static and identical on every
# architecture, and running the Angular build under QEMU for arm64 is slow and flaky.
FROM --platform=$BUILDPLATFORM node:22-alpine AS build
WORKDIR /app
COPY package.json package-lock.json .npmrc ./
RUN npm ci --no-fund --no-audit
COPY . .
RUN npx ng build

# Unprivileged variant: runs as uid 101 and listens on 8080, so it satisfies the Kubernetes
# "restricted" Pod Security Standard.
FROM nginxinc/nginx-unprivileged:1.29-alpine
ARG VERSION=dev
LABEL org.opencontainers.image.title="Easy ETL console" \
      org.opencontainers.image.description="Web console for the Easy ETL admin API" \
      org.opencontainers.image.version="${VERSION}" \
      org.opencontainers.image.source="https://github.com/xiidea/eztl"
ENV EZTL_VERSION=${VERSION}
COPY --from=build --chown=101:101 /app/dist/web/browser /usr/share/nginx/html
COPY docker/nginx.conf.template /etc/nginx/templates/default.conf.template
COPY --chmod=755 docker/entrypoint.sh /docker-entrypoint.d/40-eztl-config.sh
EXPOSE 8080
