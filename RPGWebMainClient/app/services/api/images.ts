import { BaseApiClient } from './base';

export class ImagesApiService extends BaseApiClient {
  private readonly endpoint = '/images';

  // Получить все локации (опционально по сценарию)
  async getImages(
    filter?: string
  ): Promise<string[]> {
    const images = await this.get<string[]>(`${this.endpoint}/${filter}`);
    return images;
  }

  async uploadImage(file: File): Promise<string> {
    const form = new FormData();
    form.append('file', file);
    return this.postMultipart<string>(`${this.endpoint}/general`, form);
  }

}

export const imagesApiService = new ImagesApiService();
