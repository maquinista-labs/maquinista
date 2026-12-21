# maquinista-ui — stateless UI slice (ADR-0019 M3 / ADR-0020).
#
# The runtime image contains the Next.js standalone bundle only: no agent
# binary, no DATABASE_URL, no gateway token. All API traffic goes to
# maquinista-router via ROUTER_URL.
# Base images come from Google's public Docker Hub mirror, not docker.io
# directly: GitHub-hosted runners hit `429 Too Many Requests: too many failed
# login attempts` on anonymous docker.io pulls (run 49902416163), and the
# mirror needs no credential.
FROM mirror.gcr.io/library/node:22-alpine AS deps
WORKDIR /app
COPY package.json package-lock.json ./
RUN npm ci

FROM mirror.gcr.io/library/node:22-alpine AS build
WORKDIR /app
COPY --from=deps /app/node_modules ./node_modules
COPY . .
ENV NEXT_TELEMETRY_DISABLED=1
RUN npm run build

FROM mirror.gcr.io/library/node:22-alpine AS runtime
WORKDIR /app
ENV NODE_ENV=production \
    NEXT_TELEMETRY_DISABLED=1 \
    PORT=3000 \
    HOSTNAME=0.0.0.0

# Next's standalone output carries its own node_modules, static assets and
# server.js. `.next/static` is not copied by Next and must ride along —
# and neither is `public/`, which carries the PWA assets (manifest icons,
# sw.js) since MAQ-446.
COPY --from=build --chown=node:node /app/.next/standalone ./
COPY --from=build --chown=node:node /app/.next/static ./.next/static
COPY --from=build --chown=node:node /app/public ./public

USER node
EXPOSE 3000
CMD ["node", "server.js"]
