package api

// Static base runtime assets ported verbatim from
// _cloudif_v143_base_files (cloudif-komodo-agent.py 5285) and
// _cloudif_preview_launcher (4052). Keep them in sync with the legacy files.

const baseDockerfileTemplate = `FROM {{PHP_FROM}}
ARG NODE_MAJOR={{NODE_ARG}}
RUN apt-get update \
 && apt-get install -y --no-install-recommends ca-certificates curl gnupg supervisor libpq-dev libpng-dev libjpeg62-turbo-dev libfreetype6-dev libzip-dev libicu-dev default-mysql-client postgresql-client unzip git \
 && curl -fsSL https://deb.nodesource.com/setup_${NODE_MAJOR}.x | bash - \
 && apt-get install -y --no-install-recommends nodejs \
 && docker-php-ext-configure gd --with-freetype --with-jpeg \
 && docker-php-ext-install -j"$(nproc)" pdo pdo_mysql mysqli pdo_pgsql pgsql gd intl zip \
 && (php -m | grep -Fqx 'Zend OPcache' || docker-php-ext-install -j"$(nproc)" opcache) \
 && a2enmod rewrite headers proxy proxy_http expires \
 && rm -rf /var/lib/apt/lists/*
COPY apache-vhost.conf /etc/apache2/sites-available/000-default.conf
COPY supervisor.conf /etc/supervisor/conf.d/cloudif.conf
COPY node-runner.sh /usr/local/bin/cloudif-node-runner
COPY health.php /opt/cloudif/health.php
RUN chmod 0755 /usr/local/bin/cloudif-node-runner
EXPOSE 80
CMD ["/usr/bin/supervisord","-n","-c","/etc/supervisor/supervisord.conf"]
`

const baseApacheVhost = `<VirtualHost *:80>
  DocumentRoot /var/www/html
  DirectoryIndex index.php index.html
  <Directory /var/www/html>
    AllowOverride All
    Options FollowSymLinks
    Require all granted
  </Directory>
  Alias /.cloudif-health /opt/cloudif/health.php
  <Location /.cloudif-health>
    Require all granted
  </Location>
  ProxyPreserveHost On
  ProxyPass /api/ http://127.0.0.1:3000/
  ProxyPassReverse /api/ http://127.0.0.1:3000/
  SetEnvIf X-Forwarded-Proto https HTTPS=on
  ErrorLog ${APACHE_LOG_DIR}/error.log
  CustomLog ${APACHE_LOG_DIR}/access.log combined
</VirtualHost>
`

const baseSupervisorConf = `[supervisord]
nodaemon=true
user=root

[program:apache]
command=/usr/sbin/apache2ctl -D FOREGROUND
autostart=true
autorestart=true
priority=10
stdout_logfile=/dev/fd/1
stdout_logfile_maxbytes=0
stderr_logfile=/dev/fd/2
stderr_logfile_maxbytes=0

[program:node]
command=/usr/local/bin/cloudif-node-runner
autostart=true
autorestart=true
startsecs=2
priority=20
stdout_logfile=/dev/fd/1
stdout_logfile_maxbytes=0
stderr_logfile=/dev/fd/2
stderr_logfile_maxbytes=0
`

const baseNodeRunner = `#!/bin/sh
set -eu
cd /var/www/html
if [ -f api/server.js ]; then
  cd api
  export HOST=127.0.0.1 PORT=3000 NODE_ENV=${NODE_ENV:-production}
  exec node server.js
fi
exec sh -c 'while :; do sleep 3600; done'
`

const baseHealthPHP = `<?php header('Content-Type: application/json'); echo json_encode(['ok'=>true,'php'=>PHP_VERSION]);`

const previewLauncherJS = `'use strict';
const fs=require('fs');const {spawn}=require('child_process');
for(const p of ['/run/apache2/apache2.pid','/var/run/apache2/apache2.pid','/run/supervisord.pid','/var/run/supervisord.pid']){try{fs.unlinkSync(p)}catch(_){}}
const env={...process.env};const file='/run/cloudif/runtime.env';
try{if(fs.existsSync(file)){for(const raw of fs.readFileSync(file,'utf8').split(/\r?\n/)){if(!raw)continue;const pos=raw.indexOf('=');if(pos<=0)throw new Error();const name=raw.slice(0,pos);if(!/^[A-Za-z_][A-Za-z0-9_]*$/.test(name))throw new Error();env[name]=String(JSON.parse(raw.slice(pos+1)));}}}catch(_){console.error('CloudIFF: falha ao carregar configuração do Preview.');process.exit(78)}
const argv=process.argv.slice(2);if(!argv.length){console.error('CloudIFF: comando base ausente.');process.exit(127)}
const child=spawn(argv[0],argv.slice(1),{stdio:'inherit',env});for(const sig of ['SIGTERM','SIGINT','SIGHUP','SIGQUIT'])process.on(sig,()=>{try{child.kill(sig)}catch(_){}});child.on('error',()=>process.exit(127));child.on('exit',code=>process.exit(Number.isInteger(code)?code:1));
`

const previewApacheSecurity = `RedirectMatch 404 (?i)(^|/)\.(git|env)(/|$)
<FilesMatch "(?i)^\.(git|env)$">
  Require all denied
</FilesMatch>
`
