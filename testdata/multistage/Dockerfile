FROM scratch AS tools
COPY busybox /bin/sh
ENV BUILD_ONLY=yes
WORKDIR /work
CMD ["/bin/sh"]

FROM tools AS build
RUN echo hello > /message

FROM scratch
COPY --from=build /message /message
