# --- build -----------------------------------------------------------------------
FROM node:24-alpine@sha256:06d7adf3e0ef61a13f1d28682726366f97a15aa1888c934d3ecec86c33918b53 AS build

WORKDIR /app

# Lockfile-first install for reproducible builds.
COPY package.json package-lock.json* ./
RUN if [ -f package-lock.json ]; then npm ci --no-audit --no-fund; else npm install --no-audit --no-fund; fi

COPY . .

# Kit 3 derives its "self" origin as https (the node adapter assumes a
# TLS-terminating proxy), so over plain HTTP every form POST fails Kit's CSRF
# check. This is a build arg, not a runtime env: Kit bakes
# kit.csrf.trustedOrigins while `npm run build` runs. Compose, kind-up, and
# CI pass PUBLIC_WEB_TRUSTED_ORIGINS (the chart value web.trustedOrigins).
# TLS deployments may leave it empty.
ARG PUBLIC_WEB_TRUSTED_ORIGINS=
RUN npm run build

# --- runtime ---------------------------------------------------------------------
FROM node:24-alpine@sha256:06d7adf3e0ef61a13f1d28682726366f97a15aa1888c934d3ecec86c33918b53

WORKDIR /app
ENV NODE_ENV=production PORT=3000
ENV ORIGIN=http://localhost:3000

COPY --from=build /app/build ./build
COPY --from=build /app/package.json ./package.json

EXPOSE 3000
USER node
CMD ["node", "build"]
