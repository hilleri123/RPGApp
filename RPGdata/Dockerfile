FROM python:3.11-slim AS system

ENV PYTHONDONTWRITEBYTECODE=1 \
    PYTHONUNBUFFERED=1

RUN apt-get update && apt-get install -y --no-install-recommends \
    build-essential \
    libpango-1.0-0 \
    libpangoft2-1.0-0 \
    libpangocairo-1.0-0 \
    libgdk-pixbuf-2.0-0 \
    libffi-dev \
    libcairo2 \
    libjpeg62-turbo \
    libgirepository-1.0-1 \
    gir1.2-pango-1.0 \
    gir1.2-gobject-2.0 \
    libgobject-2.0-0 \
    && rm -rf /var/lib/apt/lists/*

WORKDIR /app
COPY requirements.txt .
RUN pip install --no-cache-dir -r requirements.txt

FROM system AS base
COPY . .

# dev (с reload + тесты)
FROM base AS dev
COPY requirements-dev.txt .
RUN pip install --no-cache-dir -r requirements-dev.txt
CMD ["uvicorn", "app.main:app", "--host", "0.0.0.0", "--port", "8000", "--reload", "--reload-dir", "/app"]

# prod
FROM base AS prod
CMD ["uvicorn", "app.main:app", "--host", "0.0.0.0", "--port", "8000"]

# PDF с итогами игры: тот же код плюс XeLaTeX и шрифты PT. Отдельный образ,
# чтобы основной не тяжелел на полгигабайта TeX. TeX ставится до кода: правка кода
# не заставляет качать его заново.
FROM system AS report
RUN apt-get update && apt-get install -y --no-install-recommends \
    texlive-xetex \
    texlive-latex-recommended \
    texlive-latex-extra \
    texlive-pictures \
    texlive-lang-cyrillic \
    fonts-paratype \
    && rm -rf /var/lib/apt/lists/*
COPY . .
CMD ["python", "-m", "app.workers.game_report"]
