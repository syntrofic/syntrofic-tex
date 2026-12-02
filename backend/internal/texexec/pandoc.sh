set -eu
mode=$1
format=$2
source_path=$3

mkdir -p /work/result /work/delivery
log=/work/pandoc.log

convert() {
  case "$mode:$format" in
    import:docx)
      cd /work/result
      pandoc --from docx+citations --to latex --standalone --citeproc \
        --extract-media=. --output main.tex /input/document
      ;;
    import:markdown)
      cd /work/result
      pandoc --from markdown --to latex --standalone --output main.tex /input/document
      ;;
    export:docx)
      cd /input
      pandoc --from latex --to docx --citeproc --number-sections --resource-path=/input \
        --output /work/result/result.docx "/input/$source_path"
      ;;
    export:markdown)
      cd /work/result
      TEXINPUTS=/input: pandoc --from latex --to markdown --resource-path=/input \
        --extract-media=. --output main.md "/input/$source_path"
      ;;
    export:html)
      cd /work/result
      TEXINPUTS=/input: pandoc --from latex --to html --standalone --mathml --resource-path=/input \
        --extract-media=. --output main.html "/input/$source_path"
      ;;
    *) return 64 ;;
  esac
}

if ! convert >"$log" 2>&1; then
  tail -c 8192 "$log" > /work/delivery/error
  exec tar -cf - -C /work/delivery error
fi
exec tar -cf - -C /work result
