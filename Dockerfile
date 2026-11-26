FROM ghcr.io/xtls/xray-core:26.11.9 AS xray-image

FROM python:3.12-alpine

ENV PYTHONUNBUFFERED=1

COPY --from=xray-image /usr/local/bin/xray /usr/local/bin/xray
COPY --from=xray-image /usr/local/share/xray/ /usr/local/lib/xray/

WORKDIR /app

COPY requirements.txt .

RUN apk add --no-cache alpine-sdk libffi-dev && pip install --no-cache-dir -r /app/requirements.txt && apk del -r alpine-sdk libffi-dev

COPY marznode/ marznode/
COPY marznode.py .

CMD ["python3", "marznode.py"]
