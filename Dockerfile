FROM golang:1.27-alpine AS build
WORKDIR /src
COPY go.* ./
RUN go mod download
COPY . .
ARG VERSION=dev
RUN CGO_ENABLED=0 go build -trimpath \
      -ldflags "-s -w -X github.com/stescobedo92/json_commit/internal/cli.Version=${VERSION}" \
      -o /out/json_commit . \
 && mkdir /out/data

# The binary is static and needs nothing else: no shell, no libraries.
FROM scratch
COPY --from=build /out/json_commit /json_commit
COPY --from=build --chown=65532:65532 /out/data /data
USER 65532:65532
ENV JSON_COMMIT_ADDR=:8080 \
    JSON_COMMIT_DATA_DIR=/data
EXPOSE 8080
VOLUME /data
HEALTHCHECK --interval=30s --timeout=3s --start-period=5s CMD ["/json_commit", "health"]
ENTRYPOINT ["/json_commit"]
CMD ["serve"]
