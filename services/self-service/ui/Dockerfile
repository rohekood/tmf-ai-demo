# Stage 1: Build the React application
FROM node:26-slim AS builder

WORKDIR /app

# Enable Yarn 2+
RUN npm install -g corepack && corepack enable

COPY package.json yarn.lock .yarnrc.yml* ./
COPY .yarn ./.yarn
COPY . .

RUN yarn install --immutable

# Build for production. DEV_LOCAL_AUTH=true (only the dev-auth compose service sets it) builds
# the dev-only local login (role picker + local token issuer) in "devauth" mode instead; the
# default build never contains it. See docs/LOCAL_TOKEN_ISSUER.md.
ARG DEV_LOCAL_AUTH=false
ARG DEV_AUTH_ISSUER_URL=http://localhost:9000
RUN if [ "$DEV_LOCAL_AUTH" = "true" ]; then \
      VITE_DEV_LOCAL_AUTH=true VITE_DEV_AUTH_ISSUER_URL="$DEV_AUTH_ISSUER_URL" yarn vite build --mode devauth; \
    else yarn build; fi

# Stage 2: Serve with Nginx
FROM nginx:stable

# Remove default nginx static assets
RUN rm -rf /usr/share/nginx/html/*

# Pin the nginx worker count and connection limits. The stock config has `worker_processes auto`,
# which starts one worker per CPU of the NODE (the chart sets no CPU limit), so the base memory
# grew with node size (about 20 MiB at 24 CPUs). 2 workers is plenty for a static site plus a
# proxy, and keeps the memory limit in the chart valid on any node. Each proxied WebSocket uses 2
# connections (client and upstream), so worker_connections is raised from 1024: 2 x 8192
# connections cover about 8000 sockets per replica. These are main/events-context directives, so
# they cannot go in the conf.d template; each sed is checked so a change to the base image's
# nginx.conf fails the build instead of silently un-pinning.
RUN sed -i -e 's/^worker_processes .*/worker_processes  2;\nworker_rlimit_nofile  20000;/' \
           -e 's/^\( *\)worker_connections .*/\1worker_connections  8192;/' /etc/nginx/nginx.conf \
    && grep -q '^worker_processes  2;$' /etc/nginx/nginx.conf \
    && grep -q '^worker_rlimit_nofile  20000;$' /etc/nginx/nginx.conf \
    && grep -q '^ *worker_connections  8192;$' /etc/nginx/nginx.conf

# Copy built assets from builder stage
COPY --from=builder /app/dist /usr/share/nginx/html

# Generate runtime config.js from container environment on startup.
COPY docker-entrypoint.d/40-generate-config.sh /docker-entrypoint.d/40-generate-config.sh
RUN chmod +x /docker-entrypoint.d/40-generate-config.sh


# Copy nginx config as a template — BFF_HOST is substituted at container startup
COPY nginx.conf /etc/nginx/templates/default.conf.template

EXPOSE 80

CMD ["nginx", "-g", "daemon off;"]
