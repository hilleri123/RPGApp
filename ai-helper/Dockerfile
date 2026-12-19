FROM python:3.11-slim AS base
RUN apt-get update && apt-get install -y --no-install-recommends ffmpeg && rm -rf /var/lib/apt/lists/*
WORKDIR /app
COPY requirements.txt .
RUN pip install --no-cache-dir -r requirements.txt
RUN useradd --create-home helper && install -d -o helper /home/helper/.cache/gigaam
COPY helper helper
ENV PYTHONUNBUFFERED=1 PYTHONDONTWRITEBYTECODE=1
USER helper

FROM base AS test
USER root
RUN pip install --no-cache-dir pytest
COPY tests tests
USER helper
CMD ["python", "-m", "pytest", "-q", "-p", "no:cacheprovider"]

FROM base AS app
CMD ["python", "-m", "helper"]
