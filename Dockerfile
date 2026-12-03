# Сборка: компилируем статический бинарник (без CGO — внешних зависимостей нет).
FROM golang:1.24-alpine AS build
WORKDIR /src
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/server ./cmd/server

# Запуск: маленький образ, отдельный пользователь без прав root.
FROM alpine:3.20
RUN adduser -D -u 10001 app && mkdir /data && chown app /data
COPY --from=build /out/server /usr/local/bin/server
USER app
ENV ADDR=:8080 DATA_DIR=/data
EXPOSE 8080
CMD ["server"]
