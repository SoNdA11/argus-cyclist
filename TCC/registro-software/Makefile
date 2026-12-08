# =====================================================================
#  Makefile — compilação do TCC (Registro de Software — Argus Cyclist)
#  Uso:
#    make               compila o documento (main.pdf)
#    make final         gera as duas versões finais em final/:
#                         - TCC_..._Argus_Cyclist.pdf (sem folha de assinaturas)
#                         - TCC_..._Argus_Cyclist_com_assinaturas.pdf
#    make clean         remove os arquivos temporários
# =====================================================================

TEX      = pdflatex -interaction=nonstopmode -halt-on-error
BIB      = bibtex
MAIN     = main
LATEXMK  = latexmk

all: build

# Compilação com latexmk (recomendado, gerencia bibtex automaticamente)
build:
	$(LATEXMK) -pdf -interaction=nonstopmode $(MAIN).tex

# Compilação manual (sem latexmk)
build-manual:
	$(TEX) $(MAIN).tex
	$(BIB) $(MAIN) || true
	$(TEX) $(MAIN).tex
	$(TEX) $(MAIN).tex

clean:
	rm -f $(MAIN).aux $(MAIN).bbl $(MAIN).blg $(MAIN).log \
	      $(MAIN).out $(MAIN).toc $(MAIN).lof $(MAIN).lot \
	      $(MAIN).fls $(MAIN).fdb_latexmk $(MAIN).synctex.gz

distclean: clean
	rm -f $(MAIN).pdf

# Versões finais: o mesmo texto, com e sem a folha de assinaturas da banca.
# A versão sem a folha define \semaprovacao antes de carregar o main.tex.
# Os arquivos auxiliares de cada versão são removidos ao final (-c).
FINAL      = TCC_Paulo_Sergio_Silva_de_Medeiros_Argus_Cyclist
FINAL_DIR  = final

final: final-simples final-assinaturas
	rm -f $(FINAL_DIR)/*.bbl

final-simples:
	mkdir -p $(FINAL_DIR)
	$(LATEXMK) -pdf -interaction=nonstopmode -jobname=$(FINAL) \
	  -output-directory=$(FINAL_DIR) \
	  -usepretex='\def\semaprovacao{1}' $(MAIN).tex
	$(LATEXMK) -c -jobname=$(FINAL) -output-directory=$(FINAL_DIR) $(MAIN).tex

final-assinaturas:
	mkdir -p $(FINAL_DIR)
	$(LATEXMK) -pdf -interaction=nonstopmode -jobname=$(FINAL)_com_assinaturas \
	  -output-directory=$(FINAL_DIR) $(MAIN).tex
	$(LATEXMK) -c -jobname=$(FINAL)_com_assinaturas -output-directory=$(FINAL_DIR) $(MAIN).tex

.PHONY: all build build-manual clean distclean final final-simples final-assinaturas
