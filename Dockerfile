FROM scratch
ENTRYPOINT ["/united"]
COPY united /
CMD ["serve"]
