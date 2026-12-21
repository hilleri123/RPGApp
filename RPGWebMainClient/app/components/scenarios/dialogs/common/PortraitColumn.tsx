'use client';

import React, { useState } from 'react';
import { Dialog, DialogContent, DialogHeader, DialogTitle } from '@/components/ui/dialog';
import ImagePicker from '@/app/components/common/MapGallery';

type PickerHandlers = {
  onSelect: (url: string) => void | Promise<void>;
  onUpload: (file: File) => Promise<void>;
};

/**
 * Левая колонка досье: иконка в углу, под ней портрет целиком.
 * Портрет открывается крупно по клику. Кнопки выбора показывают уже
 * загруженные картинки и дают загрузить свою.
 */
export function PortraitColumn({
  name,
  iconSrc,
  imgSrc,
  hasImg,
  editable,
  pickerIcon,
  icon,
  img,
  iconExtra,
}: {
  name: string;
  iconSrc: string;
  imgSrc: string;
  /** Есть ли настоящий портрет: заглушку крупно не открываем. */
  hasImg: boolean;
  editable: boolean;
  pickerIcon: React.ComponentType<React.SVGProps<SVGSVGElement>>;
  icon: PickerHandlers & { title: string };
  img: PickerHandlers & { title: string };
  /** Ещё способы выбрать иконку (например, поиск по Flaticon). */
  iconExtra?: React.ReactNode;
}) {
  const [zoom, setZoom] = useState(false);

  return (
    <div className="flex w-full flex-row gap-3 sm:w-40 sm:shrink-0 sm:flex-col">
      <div className="flex flex-col gap-1">
        <img
          src={iconSrc}
          alt="Иконка"
          className="h-16 w-16 rounded-md border border-gray-700 bg-gray-900 object-cover"
        />
        {editable && (
          <div className="flex items-center">
            <ImagePicker
              icon={pickerIcon}
              filter="icon"
              title={icon.title}
              buttonText="Загрузить иконку"
              label="Иконка"
              onSelect={icon.onSelect}
              onUpload={icon.onUpload}
            />
            {iconExtra}
          </div>
        )}
      </div>

      <div className="flex flex-1 flex-col gap-1 sm:flex-none">
        <button
          type="button"
          disabled={!hasImg}
          onClick={() => setZoom(true)}
          title={hasImg ? 'Открыть крупно' : undefined}
          className="block w-32 overflow-hidden rounded-md border border-gray-700 bg-gray-900 enabled:hover:border-gray-500 sm:w-40"
        >
          <img src={imgSrc} alt="Портрет" className="aspect-[3/4] w-full object-cover" />
        </button>
        {editable && (
          <div>
            <ImagePicker
              icon={pickerIcon}
              filter="image"
              title={img.title}
              buttonText="Загрузить портрет"
              label="Портрет"
              onSelect={img.onSelect}
              onUpload={img.onUpload}
            />
          </div>
        )}
      </div>

      <Dialog open={zoom} onOpenChange={setZoom}>
        <DialogContent className="max-w-4xl border-gray-700 bg-gray-950 p-3">
          <DialogHeader>
            <DialogTitle className="text-sm text-gray-300">{name}</DialogTitle>
          </DialogHeader>
          <img src={imgSrc} alt={name} className="mx-auto max-h-[80vh] w-auto rounded object-contain" />
        </DialogContent>
      </Dialog>
    </div>
  );
}
