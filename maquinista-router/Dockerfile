# Build the router slice without dragging in the agent module or the UI.
# Base images come from Google's public Docker Hub mirror, not docker.io
# directly: GitHub-hosted runners hit `429 Too Many Requests: too many failed
# login attempts` on anonymous docker.io pulls (run 49902416163), and the
# mirror needs no credential.
FROM mirror.gcr.io/library/golang:1.25 AS build
WORKDIR /src/maquinista-router
COPY go.mod ./
COPY *.go ./
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/maquinista-router .

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/maquinista-router /usr/local/bin/maquinista-router
EXPOSE 8080
ENTRYPOINT ["/usr/local/bin/maquinista-router"]
