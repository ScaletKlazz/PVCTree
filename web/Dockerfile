# syntax=docker/dockerfile:1
#   docker build -t <registry>/pvc-gateway:web-<ver> web/
# NGINX_IMAGE may be the stock nginx:alpine or nginxinc/nginx-unprivileged; either way the container runs as user 101 and listens on 8080.
ARG BUN_IMAGE=oven/bun:1
ARG NGINX_IMAGE=nginxinc/nginx-unprivileged:1.27-alpine

FROM --platform=$BUILDPLATFORM ${BUN_IMAGE} AS build
WORKDIR /app
COPY package.json bun.lock* ./
RUN bun install --frozen-lockfile
COPY . .
RUN bun run build

FROM ${NGINX_IMAGE}
# Replaces the image's main config: the stock one has "user nginx" and writes /var/run/nginx.pid and /var/cache/nginx, which a non-root
# user cannot. Ours puts pid and temp files in /tmp, so nothing needs chown and both base images behave the same.
COPY nginx-main.conf /etc/nginx/nginx.conf
COPY nginx.conf /etc/nginx/conf.d/default.conf
COPY --from=build /app/dist /usr/share/nginx/html
# 101 is "nginx" in both images; a numeric id lets Kubernetes verify runAsNonRoot.
USER 101
EXPOSE 8080
