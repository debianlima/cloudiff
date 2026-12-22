# Lab candidate image: static, non-root, no shell, serves one fixed body on
# :8080. The executor requires Config.User to be rootless; 65532:65532 matches
# the hardened docker create flags it applies.
FROM scratch
ARG BODY=lab-body
COPY bin/labweb /labweb
ENV LAB_BODY=$BODY
USER 65532:65532
EXPOSE 8080
ENTRYPOINT ["/labweb"]
