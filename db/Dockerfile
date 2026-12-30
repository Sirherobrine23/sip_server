FROM postgres:17

COPY init.sh schema.sql /voip-db/
RUN chmod 0755 /voip-db/init.sh

ENTRYPOINT ["bash", "/voip-db/init.sh"]
