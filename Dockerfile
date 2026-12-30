FROM golang:alpine AS builder

WORKDIR /app

COPY . .

RUN go run unzip.go && rm unzip.go \
    && mkdir -p /app/static \
    && unzip -q mi-ui-static.zip -d /app/static

RUN go build -mod=vendor -o main .

FROM alpine:3.18

WORKDIR /app

COPY --from=builder /app/main /app/main
COPY --from=builder /app/static /app/static

EXPOSE 6789

CMD ["./main","--config=/app/data/config.yaml","--workdirectory=/app/data/","--databasepath=/app/data/database.db","--autocheckupdate=false"]