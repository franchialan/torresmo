# The API as an image, for ./torresmo.sh deploy. The runtime image has no
# shell: service names (postgres.default, ...) still resolve, through the
# container runtime's DNS.
FROM golang:1.26-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY *.go ./
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /tasks-api .

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /tasks-api /tasks-api
EXPOSE 8080
ENTRYPOINT ["/tasks-api"]
