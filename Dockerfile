# Build:  docker build -t rtp2httpd-auth-gateway .
# Mirror example (mainland China): --build-arg NODE_IMAGE=docker.m.daocloud.io/library/node:22-alpine
ARG NODE_IMAGE=node:22-alpine
FROM ${NODE_IMAGE}

ENV NODE_ENV=production
WORKDIR /app

# Zero runtime dependencies: only the standard library is used.
COPY package.json ./
COPY src ./src

USER node
EXPOSE 8080

HEALTHCHECK --interval=30s --timeout=5s --start-period=5s --retries=3 \
  CMD ["node", "src/server.js", "--healthcheck"]

CMD ["node", "src/server.js"]
