"""Basic TVBox Spider lifecycle for sources with their own request helpers.

Source implementations provide their content and playback methods. This module
does not load providers or issue network requests during import.
"""


class Spider:
    def init(self, extend=""):
        self.extend = extend

    def getName(self):
        return type(self).__name__

    def getDependence(self):
        return []

    def setExtendInfo(self, extend):
        self.extend = extend

    def destroy(self):
        pass
