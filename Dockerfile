FROM golang:1.27-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -o /wallet-ledger .

# Only the program: no shell, and it doesn't run as root.
FROM gcr.io/distroless/static-debian13:nonroot
COPY --from=build /wallet-ledger /wallet-ledger
ENTRYPOINT ["/wallet-ledger"]
