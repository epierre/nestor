# Image for isolated PDF text extraction, started only by sandboxd, one throwaway container per run.
# Built from the repository root: docker compose -f deploy/docker-compose.yml --profile build build pdf-extractor
FROM alpine:3.21
RUN apk add --no-cache poppler-utils
USER 65532:65532
WORKDIR /tmp
ENTRYPOINT ["pdftotext"]
