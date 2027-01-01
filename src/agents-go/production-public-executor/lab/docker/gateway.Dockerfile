# Lab publication gateway: proxies :18150 to the container that holds the
# routing alias, with modes used to drive mismatch/timeout/failure paths.
FROM scratch
COPY bin/labgateway /labgateway
USER 65534:65534
EXPOSE 18150
ENTRYPOINT ["/labgateway", "-listen", ":18150", "-target", "http://cloudif-production-active:8080"]
