'use client';

import React, { useState, useEffect, useRef } from "react";
import { Dialog, DialogContent, DialogHeader, DialogTitle } from "@/components/ui/dialog";
import { Button } from "@/components/ui/button";
import { Plus } from "lucide-react";
import { imagesApiService } from "@/app/services/api/images";

interface ImagePickerProps {
  icon: React.ComponentType<React.SVGProps<SVGSVGElement>>;
  onSelect: (url: string) => void;
  onUpload: (file: File) => Promise<void>;
  filter?: string;
  title?: string;
  buttonText?: string;
  /** Подпись на кнопке рядом со значком. Без неё — только значок. */
  label?: string;
}

export default function ImagePicker({
  icon,
  onSelect,
  onUpload,
  filter,
  title = "Выбор фона карты",
  buttonText = "Выбрать фон карты",
  label,
}: ImagePickerProps) {
  const square = filter === "icon";
  const [open, setOpen] = useState(false);
  const [images, setImages] = useState<string[]>([]);
  const [loading, setLoading] = useState(false);
  const [uploading, setUploading] = useState(false);
  const inputRef = useRef<HTMLInputElement | null>(null);

  const fetchImages = async () => {
    if (!open) return;
    setLoading(true);
    try {
      const tmp = await imagesApiService.getImages(filter);
      setImages(tmp);
    } finally {
      setLoading(false);
    }
  };

  useEffect(() => {
    fetchImages();
    // eslint-disable-next-line
  }, [open]);

  const handleUpload = async (e: React.ChangeEvent<HTMLInputElement>) => {
    const file = e.target.files?.[0];
    if (!file) return;
    setUploading(true);
    try {
      await onUpload(file);
      fetchImages();
    } finally {
      setUploading(false);
      if (inputRef.current) inputRef.current.value = "";
    }
  };
  const IconComponent = icon;

  const handleDrop = async (e: React.DragEvent<HTMLLabelElement>) => {
    e.preventDefault();
    e.stopPropagation();
    const file = e.dataTransfer.files?.[0];
    if (!file || !file.type.startsWith('image/')) return;
    setUploading(true);
    try {
      await onUpload(file);
      fetchImages();
    } finally {
      setUploading(false);
    }
  };

  const handleDragOver = (e: React.DragEvent<HTMLLabelElement>) => {
    e.preventDefault();
    e.stopPropagation();
  };

  return (
    <>
      <Button variant="ghost" size={label ? "sm" : "default"} className={label ? "h-7 gap-1 px-2 text-xs" : ""} title={title} onClick={() => setOpen(true)}>
        {icon && <IconComponent className="w-4 h-4" />}
        {label}
      </Button>
      <Dialog open={open} onOpenChange={setOpen}>
        <DialogContent className="max-w-3xl">
          <DialogHeader>
            <DialogTitle>{title}</DialogTitle>
          </DialogHeader>
          <div className="flex gap-6 flex-col md:flex-row">
            {/* Галерея: прокручиваемая */}
            <div className="flex-1 min-w-[140px]">
              <div className="font-medium mb-2 text-xs text-gray-400">
                Уже загруженные{images.length ? ` · ${images.length}` : ""}
              </div>
              <div
                className={`grid ${square ? "grid-cols-5 sm:grid-cols-8 lg:grid-cols-12" : "grid-cols-3 sm:grid-cols-5 lg:grid-cols-7"} gap-2 overflow-y-auto pr-1`}
                style={{ maxHeight: "60vh", minHeight: 110 }}
              >
                {loading ? (
                  <div>Загрузка...</div>
                ) : images.map((url) => (
                  <button
                    key={url}
                    className={`${square ? "aspect-square" : "aspect-[4/3]"} bg-gray-800 rounded border border-gray-700 hover:border-blue-500 overflow-hidden`}
                    type="button"
                    onClick={() => {
                      setOpen(false);
                      onSelect(url);
                    }}
                  >
                    <img src={url} alt="" loading="lazy" className={`${square ? "object-cover" : "object-contain"} w-full h-full`} />
                  </button>
                ))}
                {!loading && images.length === 0 && (
                  <div className="col-span-2 text-xs text-gray-400">Нет загруженных файлов</div>
                )}
              </div>
            </div>
            {/* Большая зона загрузки */}
            <div className="w-full md:max-w-[15rem] flex flex-col gap-4">
              <div className="font-medium mb-2 text-xs text-gray-400">Загрузить файл</div>
              <label
                htmlFor="img-upload"
                className="flex flex-col items-center justify-center border-2 border-dashed border-gray-600 rounded-lg bg-gray-900 py-6 px-3 cursor-pointer hover:bg-gray-800 transition"
                style={{ minHeight: 120 }}
                onDrop={handleDrop}
                onDragOver={handleDragOver}
              >
                <Plus className="w-6 h-6 text-blue-500 mb-2" />
                <span className="text-sm text-gray-300 mb-2 text-center">Перетащите или выберите изображение</span>
                <input
                  id="img-upload"
                  type="file"
                  accept="image/*"
                  className="hidden"
                  ref={inputRef}
                  onChange={handleUpload}
                  disabled={uploading}
                />
                {uploading && <div className="text-xs text-blue-400 mt-2">Загрузка...</div>}
                {!uploading && (
                  <Button
                    type="button"
                    size="sm"
                    onClick={() => inputRef.current?.click()}
                    disabled={uploading}
                  >
                    {buttonText}
                  </Button>
                )}
              </label>
            </div>
          </div>
        </DialogContent>
      </Dialog>
    </>
  );
}
