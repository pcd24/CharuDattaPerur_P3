# Harness image: Python 3 (standard library only) + the Go load generator.
FROM golang:1.24-alpine AS loadgen
WORKDIR /src
COPY loadgen/ ./
RUN CGO_ENABLED=0 go build -o /out/loadgen .

FROM python:3.12-alpine
WORKDIR /harness
COPY --from=loadgen /out/loadgen /usr/local/bin/loadgen
COPY . .
ENTRYPOINT ["sh", "run_all.sh"]
