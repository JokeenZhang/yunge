FROM mcr.microsoft.com/playwright:v1.50.0-noble

WORKDIR /app

ENV NODE_ENV=production \
    PORT=3000 \
    RESTART_AFTER_TASKS=50

COPY package.json ./
RUN npm install --omit=dev

COPY server.mjs ./

USER pwuser
EXPOSE 3000

CMD ["node", "server.mjs"]
