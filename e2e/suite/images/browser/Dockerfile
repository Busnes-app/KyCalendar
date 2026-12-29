# kye2e/browser: Chromium and the scripts that drive the shipped web apps (visit.mjs, newcomer.mjs). Never pushed.
FROM mcr.microsoft.com/playwright:v1.66.0-noble@sha256:34fd38488e4367bb217f88795119f8f07eb2822ee8684d7f24d3430945319bbe
WORKDIR /suite
COPY package.json package-lock.json ./
RUN npm ci --ignore-scripts --no-audit --no-fund
COPY visit.mjs newcomer.mjs ./
RUN install -d -o pwuser -g pwuser -m 700 /profile
USER pwuser
ENTRYPOINT ["node", "/suite/visit.mjs"]
