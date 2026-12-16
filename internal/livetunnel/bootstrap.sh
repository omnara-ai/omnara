# The installer clears its environment. Keep the proxy stand-ins in its
# private staging directory and restrict curl to the exact installer origin.
if [ "$g" = daemon_install ] && [ -n "${OMNARA_PROXY_ID:-}" ]; then
  umask 077
  printf 'Cf-Access-Client-Id: %s\nCf-Access-Client-Secret: %s\n' \
    "$OMNARA_PROXY_ID" "${OMNARA_PROXY_KEY:?}" > "$d/headers"
  printf '%s\n' "${OMNARA_INSTALLER_URL%/install/omnarad.sh}" > "$d/origin"
  cat > "$d/curl" <<'CURL'
#!/bin/sh
dir=${0%/*}
PATH=${PATH#*:}
read -r origin < "$dir/origin"
for url do :; done
case "$url" in
  "$origin"/*) exec curl "$@" --header "@$dir/headers" --max-redirs 0 ;;
  *) exit 1 ;;
esac
CURL
  chmod 700 "$d/curl"
  export PATH="$d:$PATH"
fi
