FROM golang:1.22-alpine AS build
WORKDIR /app
COPY go.mod go.sum ./
RUN go mod download
COPY .. .
RUN CGO_ENABLED=0 go build -o /bin/api .

FROM alpine:3.20
RUN adduser -D -H -u 10001 app
USER app
COPY --from=build /bin/api /api
EXPOSE 8080
ENTRYPOINT ["/api"]
