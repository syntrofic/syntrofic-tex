FROM docker.io/library/alpine:3.24.4@sha256:f59abe656b692d901e184be3445e084786602108599d2a51d229c0f5a48c71bf
RUN apk add --no-cache py3-pillow py3-pip \
 && python3 -m pip install --break-system-packages --no-cache-dir --no-deps img2pdf==0.6.3 \
 && apk del py3-pip
USER 65534:65534
