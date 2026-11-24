FROM tobyxdd/hysteria:v2 AS hysteria-image
# Use the same sing-box build shipped by the upstream Marznode image.
FROM dawsh/marznode@sha256:64734e9a0a075cd4da590765ed11f86c564ba311a339dab72b0976438104adab AS sing-box-image
FROM ghcr.io/xtls/xray-core:26.11.9 AS xray-image

FROM python:3.12-alpine

ENV PYTHONUNBUFFERED=1

COPY --from=hysteria-image /usr/local/bin/hysteria /usr/local/bin/hysteria
COPY --from=sing-box-image /usr/local/bin/sing-box /usr/local/bin/sing-box
COPY --from=xray-image /usr/local/bin/xray /usr/local/bin/xray
COPY --from=xray-image /usr/local/share/xray/ /usr/local/lib/xray/

WORKDIR /app

COPY . .

RUN apk add --no-cache alpine-sdk libffi-dev && pip install --no-cache-dir -r /app/requirements.txt && apk del -r alpine-sdk libffi-dev

CMD ["python3", "marznode.py"]
