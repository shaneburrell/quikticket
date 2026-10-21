# --- build -----------------------------------------------------------------------
FROM node:24-alpine AS build

WORKDIR /app

# Lockfile-first install for reproducible builds.
COPY package.json package-lock.json* ./
RUN if [ -f package-lock.json ]; then npm ci --no-audit --no-fund; else npm install --no-audit --no-fund; fi

COPY . .

# Kit 3 derives its "self" origin as https (the node adapter assumes a
# TLS-terminating proxy), so over plain HTTP every form POST fails Kit's CSRF
# check. Compose bakes the plain dev origin in; TLS deployments leave it empty.
ARG PUBLIC_WEB_TRUSTED_ORIGINS=
RUN npm run build

# --- runtime ---------------------------------------------------------------------
FROM node:24-alpine

WORKDIR /app
ENV NODE_ENV=production PORT=3000
ENV ORIGIN=http://localhost:3000

COPY --from=build /app/build ./build
COPY --from=build /app/package.json ./package.json

EXPOSE 3000
USER node
CMD ["node", "build"]
