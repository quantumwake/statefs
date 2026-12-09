# Build the Vite app, serve it via nginx (which proxies /api to the cluster).
FROM node:22-alpine AS build
WORKDIR /app
COPY package.json package-lock.json* ./
RUN npm install
COPY . .
RUN npm run build

FROM nginx:alpine
COPY nginx.conf.template /etc/nginx/templates/default.conf.template
# CSP_CONNECT_SRC defaults empty: this console talks same-origin only
# (SR-24), so its connect-src is just 'self'. nginx's own entrypoint
# envsubst's every template against the container's environment, so a
# new template variable must be added here or it is never substituted.
# CONSOLE_TOKEN (RFC-0023) is the same rule:
# defaults empty, which is CORRECT and fail-closed — the directory
# answers 503 on the three move routes until an operator configures a
# real console credential (chart values.yaml's consoleCredential).
ENV DIRECTORY_URL=http://directory:8090 CLUSTER_TOKEN="" CONSOLE_TOKEN="" CSP_CONNECT_SRC=""
COPY --from=build /app/dist /usr/share/nginx/html
EXPOSE 80
