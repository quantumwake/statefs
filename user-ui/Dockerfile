# Build the Vite app, serve it via nginx (which proxies /api to the cluster).
FROM node:22-alpine AS build
WORKDIR /app
COPY package.json package-lock.json* ./
RUN npm install
COPY . .
RUN npm run build

FROM nginx:alpine
COPY nginx.conf.template /etc/nginx/templates/default.conf.template
# CSP_CONNECT_SRC names the query service origin this console calls
# directly, cross-origin (SR-24); "" until the chart sets it, same as no
# extra connect-src. nginx's own entrypoint envsubst's every template
# against the container's environment, so a new template variable must
# be added here or it is never substituted.
# OIDC_* configure "Sign in with SSO" (/config.json); "" = no button.
# PRODUCT_* name the product and its links (/config.json); "" = generic.
# CONSOLE_CLUSTERS: "off" hides the "Clusters" entry; "soon" shows it
# disabled, with "Coming soon" (/config.json).
# CONSOLE_PLUGINS: plugin services, comma separated, each "url" or
# "url|redirect-origin|..."; "" hides the Plugins section (/config.json,
# docs/user-console-plugins.md).
ENV DIRECTORY_URL=http://directory:8090 CLUSTER_TOKEN="" CSP_CONNECT_SRC="" \
    OIDC_ISSUER="" OIDC_CLIENT_ID="" OIDC_TENANT="" OIDC_LABEL="" OIDC_SCOPE="" \
    PRODUCT_NAME="" PRODUCT_TAGLINE="" PRODUCT_DOCS_URL="" PRODUCT_SUPPORT_URL="" \
    CONSOLE_CLUSTERS="off" CONSOLE_PLUGINS=""
COPY --from=build /app/dist /usr/share/nginx/html
EXPOSE 80
